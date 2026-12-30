package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/routing"
)

func TestSchedulerRunsRecoversPanicsAndStopsCleanly(t *testing.T) {
	sched := NewScheduler(nil)
	var runs atomic.Int32
	sched.Add(Job{
		Name:       "flaky",
		Interval:   15 * time.Millisecond,
		RunOnStart: true,
		Run: func(ctx context.Context) error {
			if runs.Add(1) == 1 {
				panic("simulated panic")
			}
			return nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sched.Run(ctx)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for runs.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("scheduler did not keep running after panic: runs=%d", runs.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not stop cleanly")
	}
}

func TestHealthProbeRecoversTrippedChannel(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
	}))
	defer upstream.Close()

	router := routing.NewRouter(nil, routing.RouterOptions{
		Circuit: routing.CircuitConfig{FailureThreshold: 1, BaseCooldown: time.Hour},
	})
	router.LoadSnapshot(nil,
		[]routing.Channel{{
			ID: "ch-1", Name: "Primary", Format: protocol.FormatOpenAIChat,
			BaseURL: upstream.URL, GroupID: "default", Enabled: true, Models: []string{"gpt-4o"},
		}},
		[]routing.ChannelKey{{ID: "k-1", ChannelID: "ch-1", APIKey: "sk-1", Enabled: true}},
	)

	// Trip the channel.
	router.RecordOutcome(protocol.Target{ChannelID: "ch-1", KeyID: "k-1"}, protocol.ExecutionReport{UpstreamStatus: 503}, &protocol.UpstreamError{StatusCode: 503, Retryable: true})
	if _, err := router.Precheck(context.Background(), routing.PrecheckQuery{Model: "gpt-4o"}); err == nil {
		t.Fatal("expected channel to be tripped")
	}

	probeJob := NewHealthProbeJob(router, ProbeOptions{
		Interval:      time.Second,
		Timeout:       time.Second,
		OnlyUnhealthy: true,
		HTTPClient:    upstream.Client(),
	})

	// While upstream returns 503, channel stays tripped.
	if err := probeJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Precheck(context.Background(), routing.PrecheckQuery{Model: "gpt-4o"}); err == nil {
		t.Fatal("expected channel to remain tripped on 503 probe")
	}

	// Once upstream returns 200, probe immediately recovers the channel.
	status.Store(http.StatusOK)
	if err := probeJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Precheck(context.Background(), routing.PrecheckQuery{Model: "gpt-4o"}); err != nil {
		t.Fatalf("expected channel recovered after healthy probe, got %v", err)
	}
}

func TestSnapshotSyncEventBusAndFallback(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo, err := routing.NewRepository(store)
	if err != nil {
		t.Fatal(err)
	}
	router := routing.NewRouter(repo, routing.RouterOptions{})
	bus := cache.NewEventBus()
	unsub, fallback := BindRoutingSnapshotSync(bus, router, time.Minute, nil)
	defer unsub()

	if err := repo.SaveChannel(ctx, routing.Channel{
		ID: "ch-live", Name: "Live", Format: protocol.FormatOpenAIChat,
		BaseURL: "https://live.test", GroupID: "default", Enabled: true, Models: []string{"gpt-5"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveChannelKey(ctx, routing.ChannelKey{ID: "k-live", ChannelID: "ch-live", APIKey: "sk-live", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// EventBus publish triggers immediate reload.
	bus.Publish(ctx, TopicRouting, 1)
	if _, err := router.Precheck(ctx, routing.PrecheckQuery{Model: "gpt-5"}); err != nil {
		t.Fatalf("expected model routable after EventBus reload, got %v", err)
	}

	// Fallback job also succeeds cleanly.
	if err := fallback.Run(ctx); err != nil {
		t.Fatalf("fallback sync failed: %v", err)
	}
}
