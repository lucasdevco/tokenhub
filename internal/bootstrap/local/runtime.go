package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/logging"
	"github.com/lucasdevco/tokenhub/internal/obslog"
)

const defaultPruneInterval = time.Hour

// Runtime owns the listener, tracked connections, gateway, and background
// maintenance loops (retention pruning & optional payload archiving) for one proxy run.
type Runtime struct {
	Errors        chan error
	logger        *slog.Logger
	server        *http.Server
	cancel        context.CancelFunc
	done          <-chan struct{}
	mu            sync.Mutex
	connections   map[net.Conn]bool
	once          sync.Once
	gateway       *localGateway
	obsSvc        *obslog.Service
	liveHub       *obslog.LiveHub
	ownedObsStore *db.Store
	bgWg          sync.WaitGroup
}

// Start binds the configured local proxy listener and starts serving traffic.
func Start(parent context.Context, config *Config) (*Runtime, error) {
	return startRuntime(parent, config, nil, nil, nil)
}

func startRuntime(parent context.Context, config *Config, sharedObs *obslog.Service, sharedLive *obslog.LiveHub, logger *slog.Logger) (*Runtime, error) {
	if logger == nil {
		logger = logging.NewLogger(logging.LoggerOptions{})
	}
	ctx, cancel := context.WithCancel(parent)
	run := &Runtime{
		Errors:      make(chan error, 1),
		logger:      logger,
		cancel:      cancel,
		done:        ctx.Done(),
		connections: make(map[net.Conn]bool),
		obsSvc:      sharedObs,
		liveHub:     sharedLive,
	}

	loggingActive := anyLoggingEnabled(config)
	if loggingActive {
		archiveStore, err := buildArchiveStore(config)
		if err != nil {
			cancel()
			return nil, err
		}
		maxBytes := config.Logging.MaxPayloadBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxPayloadBytes
		}
		if run.liveHub == nil {
			run.liveHub = obslog.NewLiveHub(config.liveTailEnabled(), maxBytes)
		} else {
			run.liveHub.Configure(config.liveTailEnabled(), maxBytes)
		}
		if run.obsSvc == nil {
			store, svc, err := openLocalObsLog(ctx, config.DatabasePath, archiveStore, maxBytes, run.liveHub.NotifyChange)
			if err != nil {
				cancel()
				return nil, err
			}
			run.ownedObsStore = store
			run.obsSvc = svc
		} else {
			run.obsSvc.Configure(obslog.RuntimeConfig{
				ArchiveStore:    archiveStore,
				CapturePayloads: true,
				MaxPayloadBytes: maxBytes,
			})
		}
		run.startMaintenanceLoops(ctx, config)
		logger.Info("local observability logging enabled",
			"db", config.DatabasePath,
			"max_payload_bytes", maxBytes,
			"live_tail", config.liveTailEnabled(),
			"archive_enabled", config.Logging.Archive.Enabled,
		)
	}

	started := false
	defer func() {
		if !started {
			cancel()
			run.bgWg.Wait()
			if run.gateway != nil {
				_ = run.gateway.Close(context.Background())
			}
			if run.ownedObsStore != nil {
				_ = run.ownedObsStore.Close()
			}
		}
	}()

	if config.Server != nil {
		proxyCfg := buildHTTPClientProxyConfig(config)
		gw, err := newLocalGateway(ctx, config, run.obsSvc, run.liveHub, logger, proxyCfg)
		if err != nil {
			cancel()
			return nil, err
		}
		run.gateway = gw

		addr := net.JoinHostPort(config.Server.Host, fmt.Sprint(config.Server.Port))
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("reverse: %w", err)
		}
		tracked := &trackedListener{Listener: listener, owner: run}
		run.server = &http.Server{
			Addr:                         addr,
			Handler:                      gw,
			ReadHeaderTimeout:            10 * time.Second,
			DisableGeneralOptionsHandler: true,
		}
		logger.Info("local proxy listening", "addr", listener.Addr().String())
		go func() {
			if err := run.server.Serve(tracked); err != nil && !errors.Is(err, http.ErrServerClosed) {
				select {
				case run.Errors <- fmt.Errorf("reverse: %w", err):
				default:
				}
			}
		}()
	}

	started = true
	return run, nil
}

func (r *Runtime) startMaintenanceLoops(ctx context.Context, cfg *Config) {
	if r.obsSvc == nil {
		return
	}
	retentionDays := DefaultLogRetentionDays
	if cfg.Logging.RetentionDays != nil {
		retentionDays = *cfg.Logging.RetentionDays
	}
	if retentionDays > 0 {
		r.bgWg.Add(1)
		go func() {
			defer r.bgWg.Done()
			ticker := time.NewTicker(defaultPruneInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour).UnixMilli()
					pruneCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					if _, err := r.obsSvc.PruneBefore(pruneCtx, cutoff); err != nil && ctx.Err() == nil {
						r.logger.Warn("local obslog prune failed", "err", err)
					}
					cancel()
				}
			}
		}()
	}

	if cfg.Logging.Archive.Enabled {
		retainHot, _ := cfg.Logging.Archive.retainHotDuration()
		interval, _ := cfg.Logging.Archive.intervalDuration()
		if interval <= 0 {
			interval = DefaultArchiveInterval
		}
		r.bgWg.Add(1)
		go func() {
			defer r.bgWg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					cutoff := time.Now().UTC().Add(-retainHot).UnixMilli()
					archCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
					if _, err := r.obsSvc.Archive(archCtx, cutoff, 200); err != nil && ctx.Err() == nil {
						r.logger.Warn("local obslog archive failed", "err", err)
					}
					cancel()
				}
			}
		}()
	}
}

func (r *Runtime) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.stop(ctx)
}

func (r *Runtime) stop(ctx context.Context) error {
	var result error
	r.once.Do(func() {
		r.logger.Info("stopping local proxy")
		r.cancel()
		if r.server != nil {
			if err := r.server.Shutdown(ctx); err != nil {
				result = errors.Join(result, err)
			}
			_ = r.server.Close()
		}
		// http.Server does not close hijacked WebSocket connections.
		r.mu.Lock()
		connections := make([]net.Conn, 0, len(r.connections))
		for conn := range r.connections {
			connections = append(connections, conn)
		}
		r.mu.Unlock()
		for _, conn := range connections {
			_ = conn.Close()
		}
		r.bgWg.Wait()
		if r.gateway != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			result = errors.Join(result, r.gateway.Close(closeCtx))
			cancel()
		}
		if r.ownedObsStore != nil {
			result = errors.Join(result, r.ownedObsStore.Close())
		}
		if result != nil {
			r.logger.Warn("local proxy shutdown failed", "err", result)
		} else {
			r.logger.Info("local proxy stopped")
		}
	})
	return result
}

// Tracking at the connection boundary also observes closes after HTTP hijacking.
type trackedListener struct {
	net.Listener
	owner *Runtime
}

func (l *trackedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tracked := &trackedConn{Conn: conn, owner: l.owner}
	l.owner.mu.Lock()
	l.owner.connections[tracked] = true
	l.owner.mu.Unlock()
	return tracked, nil
}

type trackedConn struct {
	net.Conn
	owner *Runtime
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.owner.mu.Lock()
	delete(c.owner.connections, c)
	c.owner.mu.Unlock()
	return err
}

func anyLoggingEnabled(cfg *Config) bool {
	if cfg.Logging.Enabled {
		return true
	}
	for _, provider := range cfg.Providers {
		if provider.Logging != nil && *provider.Logging {
			return true
		}
	}
	return false
}

func buildArchiveStore(cfg *Config) (obslog.ObjectStore, error) {
	if !cfg.Logging.Archive.Enabled {
		return nil, nil
	}
	return obslog.NewFSObjectStore(cfg.Logging.Archive.Dir)
}

func openLocalObsLog(ctx context.Context, dbPath string, archiveStore obslog.ObjectStore, maxBytes int, onChange func()) (*db.Store, *obslog.Service, error) {
	raw, err := sqlite.OpenRaw(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("local obslog: open sqlite %s: %w", dbPath, err)
	}
	store, err := obslog.OpenLocalStore(ctx, raw)
	if err != nil {
		_ = raw.Close()
		return nil, nil, err
	}
	svc, err := obslog.NewService(obslog.Options{
		Store:           store,
		ArchiveStore:    archiveStore,
		CapturePayloads: true,
		MaxPayloadBytes: maxBytes,
		OnChange:        onChange,
	})
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, svc, nil
}
