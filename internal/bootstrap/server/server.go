package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/auth"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/buildinfo"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/logging"
	"github.com/lucasdevco/tokenhub/internal/infra/telemetry"
	"github.com/lucasdevco/tokenhub/internal/obslog"
	"github.com/lucasdevco/tokenhub/internal/provider"
	"github.com/lucasdevco/tokenhub/internal/routing"
	"github.com/lucasdevco/tokenhub/internal/transport/admin"
	"github.com/lucasdevco/tokenhub/internal/transport/gateway"
	"github.com/lucasdevco/tokenhub/internal/usecase/adminops"
	"github.com/lucasdevco/tokenhub/internal/usecase/commerce"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
	"github.com/lucasdevco/tokenhub/internal/worker"
	"github.com/lucasdevco/tokenhub/web/serverdist"
)

const heartbeatInterval = 10 * time.Second

// App owns the lifecycle of cmd/tokenhub-server.
type App struct {
	cfg            Config
	logger         *slog.Logger
	metrics        *telemetry.Metrics
	coreDB         *db.Store
	bus            *cache.EventBus
	dbLimiter      *cache.DBLimiter
	routingRepo    *routing.Repository
	router         *routing.Router
	billingSvc     *billing.Service
	auditSvc       *audit.Service
	authSvc        *auth.Service
	obsLogSvc      *obslog.Service
	adminOps       *adminops.UseCase
	commerceUC     *commerce.UseCase
	adminHandler   *admin.Handler
	providerClient *provider.Client
	gatewayHandler *gateway.Handler
	httpServer     *http.Server
	listener       net.Listener
	bannerOut      io.Writer
	ready          atomic.Bool
	closeOnce      sync.Once
}

// SetBannerOutput configures an optional writer for the startup banner.
// Banner output is automatically suppressed when LogFormat is "json".
func (a *App) SetBannerOutput(w io.Writer) { a.bannerOut = w }

// New validates cfg, opens Core DB (SQLite or PostgreSQL), runs migrations,
// and wires HTTP routes without binding the network listener yet.
func New(ctx context.Context, cfg Config) (*App, error) {
	cfg.normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	logger := logging.NewLogger(logging.LoggerOptions{
		Format: cfg.LogFormat,
		Color:  cfg.LogColor,
	})

	coreDB, err := openCoreDB(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}

	providerClient, err := provider.NewClient(provider.ClientOptions{
		ProxyURL: cfg.Gateway.ProxyURL,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}

	routingRepo, err := routing.NewRepository(coreDB)
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	if err := syncConfigUpstreams(ctx, coreDB, routingRepo, cfg.Upstreams); err != nil {
		_ = coreDB.Close()
		return nil, fmt.Errorf("server: seed upstreams: %w", err)
	}
	router := routing.NewRouter(routingRepo, routing.RouterOptions{})
	if _, err := router.Reload(ctx); err != nil {
		_ = coreDB.Close()
		return nil, fmt.Errorf("server: initial routing reload: %w", err)
	}

	billingSvc, err := billing.NewService(coreDB, billing.ServiceOptions{
		InstanceID:           cfg.InstanceID,
		MaxStreamDuration:    cfg.Billing.MaxStreamDuration,
		MaxSingleChargeUnits: cfg.Billing.MaxSingleChargeUnits,
		Logger:               logger,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	for _, p := range cfg.Billing.DefaultPrices {
		if _, err := billingSvc.SaveModelPrice(ctx, p); err != nil {
			_ = coreDB.Close()
			return nil, fmt.Errorf("server: seed model price %s: %w", p.Model, err)
		}
	}
	if _, err := billingSvc.ReloadPricing(ctx); err != nil {
		_ = coreDB.Close()
		return nil, fmt.Errorf("server: initial pricing reload: %w", err)
	}

	var dbLimiter *cache.DBLimiter
	var limiterBackend cache.RateLimiter = cache.NewMemoryLimiter()
	if cfg.RateLimit.Backend == "db" {
		dbLimiter, err = cache.NewDBLimiter(coreDB, cache.DBLimiterOptions{})
		if err != nil {
			_ = coreDB.Close()
			return nil, err
		}
		limiterBackend = dbLimiter
	}

	bus := cache.NewEventBus()
	metrics := telemetry.NewMetrics()

	auditSvc, err := audit.NewService(coreDB, audit.Options{})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	jwtSecret, err := resolveJWTSecret(cfg)
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	authSvc, err := auth.NewService(coreDB, auth.ServiceOptions{
		JWTSecret:    jwtSecret,
		SessionTTL:   cfg.Admin.SessionTTL,
		ReauthMaxAge: cfg.Admin.ReauthMaxAge,
		Audit:        authAuditAdapter{svc: auditSvc},
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	if _, err := authSvc.ReloadRBAC(ctx); err != nil {
		_ = coreDB.Close()
		return nil, fmt.Errorf("server: initial rbac reload: %w", err)
	}
	if cfg.Admin.BootstrapUser != "" && cfg.Admin.BootstrapPass != "" {
		tenant := cfg.Admin.BootstrapTenant
		if tenant == "" {
			tenant = "default"
		}
		if _, err := authSvc.EnsureBootstrapAdmin(ctx, tenant, cfg.Admin.BootstrapUser, cfg.Admin.BootstrapPass); err != nil {
			_ = coreDB.Close()
			return nil, fmt.Errorf("server: seed bootstrap admin: %w", err)
		}
	}

	multiNodeNotify := func(nCtx context.Context, topic string) {
		if coreDB.Dialect() == db.DialectPostgres && cfg.MultiNode {
			_ = postgres.Notify(nCtx, coreDB, cfg.Routing.PGNotifyChannel, topic)
		}
	}
	adminOpsUC, err := adminops.New(adminops.Options{
		Store:        coreDB,
		RoutingRepo:  routingRepo,
		BillingSvc:   billingSvc,
		AuthSvc:      authSvc,
		AuditSvc:     auditSvc,
		Bus:          bus,
		Notify:       multiNodeNotify,
		ReauthMaxAge: cfg.Admin.ReauthMaxAge,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	commerceUC, err := commerce.New(commerce.Options{
		Store:          coreDB,
		BillingSvc:     billingSvc,
		AuditSvc:       auditSvc,
		WebhookSecrets: cfg.Commerce.WebhookSecrets,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	var archiveStore obslog.ObjectStore
	switch cfg.Observability.Archive.Backend {
	case "s3":
		if cfg.Observability.Archive.S3Endpoint != "" && cfg.Observability.Archive.S3Bucket != "" {
			archiveStore = &obslog.S3ObjectStore{
				Endpoint:        cfg.Observability.Archive.S3Endpoint,
				Bucket:          cfg.Observability.Archive.S3Bucket,
				Region:          cfg.Observability.Archive.S3Region,
				AccessKeyID:     cfg.Observability.Archive.S3AccessKey,
				SecretAccessKey: cfg.Observability.Archive.S3SecretKey,
			}
		}
	case "fs":
		if cfg.Observability.Archive.Dir != "" {
			fsStore, fsErr := obslog.NewFSObjectStore(cfg.Observability.Archive.Dir)
			if fsErr != nil {
				_ = coreDB.Close()
				return nil, fmt.Errorf("server: open obs archive dir: %w", fsErr)
			}
			archiveStore = fsStore
		}
	}
	obsLogSvc, err := obslog.NewService(obslog.Options{
		Store:           coreDB,
		ArchiveStore:    archiveStore,
		CapturePayloads: cfg.Observability.shouldCapturePayloads(),
		MaxPayloadBytes: cfg.Observability.MaxPayloadBytes,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}

	adminHandler, err := admin.NewHandler(admin.Options{
		Auth:     authSvc,
		AdminOps: adminOpsUC,
		Commerce: commerceUC,
		Routing:  routingRepo,
		Billing:  billingSvc,
		Audit:    auditSvc,
		ObsLog:   obsLogSvc,
		Logger:   logger,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}

	var biller relay.Biller = relay.NoopBiller{}
	if cfg.Billing.Enabled {
		biller = billingAdapter{svc: billingSvc}
	}

	adapter := routingAdapter{router: router}
	relayUC, err := relay.New(adapter, providerClient, biller, logger)
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}
	relayUC.SetMetrics(metrics)
	if cfg.Observability.isEnabled() {
		maxBytes := 0
		if cfg.Observability.shouldCapturePayloads() {
			maxBytes = cfg.Observability.MaxPayloadBytes
		}
		relayUC.SetObserver(obslogRelayAdapter{svc: obsLogSvc, logger: logger}, maxBytes)
	}
	gwAuth := compositeGatewayAuth{
		authSvc:   authSvc,
		staticKey: strings.TrimSpace(cfg.Gateway.APIKey),
	}
	var gwLimiter gateway.RateLimiter
	if cfg.RateLimit.RPM > 0 || cfg.RateLimit.TPM > 0 {
		gwLimiter = gatewayRateLimiter{
			limiter: limiterBackend,
			rpm:     cfg.RateLimit.RPM,
			tpm:     cfg.RateLimit.TPM,
		}
	}
	gwHandler, err := gateway.New(relayUC, gateway.Options{
		MaxBodyBytes: cfg.Gateway.MaxBodyBytes,
		Auth:         gwAuth,
		Limiter:      gwLimiter,
		Models:       adapter,
		Logger:       logger,
	})
	if err != nil {
		_ = coreDB.Close()
		return nil, err
	}

	app := &App{
		cfg:            cfg,
		logger:         logger,
		metrics:        metrics,
		coreDB:         coreDB,
		bus:            bus,
		dbLimiter:      dbLimiter,
		routingRepo:    routingRepo,
		router:         router,
		billingSvc:     billingSvc,
		auditSvc:       auditSvc,
		authSvc:        authSvc,
		obsLogSvc:      obsLogSvc,
		adminOps:       adminOpsUC,
		commerceUC:     commerceUC,
		adminHandler:   adminHandler,
		providerClient: providerClient,
		gatewayHandler: gwHandler,
	}
	app.httpServer = &http.Server{
		Addr:              cfg.Listen,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return app, nil
}

func openCoreDB(ctx context.Context, cfg DatabaseConfig) (*db.Store, error) {
	switch cfg.Driver {
	case "postgres":
		return postgres.Open(ctx, cfg.DSN, postgres.Options{
			MaxOpenConns:    cfg.MaxOpenConns,
			MaxIdleConns:    cfg.MaxIdleConns,
			ConnMaxLifetime: cfg.ConnMaxLifetime,
			ConnMaxIdleTime: cfg.ConnMaxIdleTime,
		})
	case "sqlite":
		if isFileSQLiteDSN(cfg.DSN) {
			if err := os.MkdirAll(filepath.Dir(cfg.DSN), 0700); err != nil {
				return nil, fmt.Errorf("server: create sqlite directory: %w", err)
			}
		}
		return sqlite.Open(ctx, cfg.DSN)
	default:
		return nil, fmt.Errorf("server: unsupported database driver %q", cfg.Driver)
	}
}

func isFileSQLiteDSN(dsn string) bool {
	s := strings.TrimSpace(dsn)
	if s == "" || s == ":memory:" || strings.HasPrefix(strings.ToLower(s), "file::memory:") {
		return false
	}
	return !strings.Contains(strings.ToLower(s), "mode=memory")
}

// resolveJWTSecret returns the configured secret, or for single-node SQLite
// zero-config deployments loads/persists a generated 32-byte secret beside the
// database so admin sessions survive local restarts.
func resolveJWTSecret(cfg Config) (string, error) {
	if s := strings.TrimSpace(cfg.Admin.JWTSecret); s != "" {
		return s, nil
	}
	if cfg.MultiNode || cfg.Database.Driver != "sqlite" || !isFileSQLiteDSN(cfg.Database.DSN) {
		return "", nil
	}
	secretPath := filepath.Join(filepath.Dir(cfg.Database.DSN), ".jwt_secret")
	if raw, err := os.ReadFile(secretPath); err == nil {
		if existing := strings.TrimSpace(string(raw)); existing != "" {
			return existing, nil
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("server: read jwt secret %s: %w", secretPath, err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("server: generate jwt secret: %w", err)
	}
	generated := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(secretPath), 0700); err != nil {
		return "", fmt.Errorf("server: create jwt secret directory: %w", err)
	}
	if err := os.WriteFile(secretPath, []byte(generated+"\n"), 0600); err != nil {
		return "", fmt.Errorf("server: write jwt secret %s: %w", secretPath, err)
	}
	return generated, nil
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "ok",
			"instance_id": a.cfg.InstanceID,
		})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !a.ready.Load() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "draining",
			})
			return
		}
		if err := a.coreDB.Ping(r.Context()); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "db_unavailable",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ready",
			"dialect": string(a.coreDB.Dialect()),
		})
	})
	mux.HandleFunc("GET /api/capabilities", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"settings": false,
			"admin":    true,
			"edition":  "server",
			"dialect":  string(a.coreDB.Dialect()),
		})
	})
	if a.metrics != nil {
		mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
			if a.router != nil {
				a.metrics.SetOpenCircuits(a.router.OpenCircuitCount())
			}
			a.metrics.Handler().ServeHTTP(w, r)
		})
	}
	if a.adminHandler != nil {
		mux.Handle("/api/auth/", a.adminHandler)
		mux.Handle("/api/admin/", a.adminHandler)
		mux.Handle("/api/commerce/", a.adminHandler)
	}
	if a.gatewayHandler != nil {
		for _, pattern := range []string{
			"GET /v1/models",
			"POST /v1/chat/completions",
			"POST /v1/responses",
			"POST /v1/messages",
			"POST /v1beta/models/",
		} {
			mux.Handle(pattern, a.gatewayHandler)
		}
	}
	mux.HandleFunc("/api/", http.NotFound)
	mux.Handle("/", serverdist.Handler())
	return telemetry.HTTPMiddleware(mux)
}

// CoreDB exposes the initialized Core DB store (primarily for wiring & tests).
func (a *App) CoreDB() *db.Store { return a.coreDB }

// Bus exposes the in-process snapshot event bus.
func (a *App) Bus() *cache.EventBus { return a.bus }

// Router exposes the live immutable-snapshot routing engine.
func (a *App) Router() *routing.Router { return a.router }

// RoutingRepo exposes the routing repository.
func (a *App) RoutingRepo() *routing.Repository { return a.routingRepo }

// Billing exposes the billing ledger and pricing service.
func (a *App) Billing() *billing.Service { return a.billingSvc }

// Auth exposes the server authentication and RBAC service.
func (a *App) Auth() *auth.Service { return a.authSvc }

// Audit exposes the append-only audit service.
func (a *App) Audit() *audit.Service { return a.auditSvc }

// Metrics exposes the Prometheus metrics registry.
func (a *App) Metrics() *telemetry.Metrics { return a.metrics }

// Ready reports whether /readyz is currently serving ready traffic.
func (a *App) Ready() bool { return a.ready.Load() }

// Listen binds the TCP listener if not already bound and returns its address.
func (a *App) Listen() (string, error) {
	if a.listener != nil {
		return a.listener.Addr().String(), nil
	}
	ln, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		return "", fmt.Errorf("server: listen %s: %w", a.cfg.Listen, err)
	}
	a.listener = ln
	return ln.Addr().String(), nil
}

// Run serves HTTP traffic, maintains instance_heartbeats, and performs graceful
// drain on ctx cancellation (flipping /readyz to 503 while keeping heartbeats alive
// during ShutdownGrace).
func (a *App) Run(ctx context.Context) error {
	addr, err := a.Listen()
	if err != nil {
		_ = a.Close()
		return err
	}

	startedAt := time.Now().UTC().UnixMilli()
	if err := a.upsertHeartbeat(ctx, startedAt, "running"); err != nil {
		_ = a.Close()
		return fmt.Errorf("server: register heartbeat: %w", err)
	}

	hbCtx, hbCancel := context.WithCancel(context.Background())
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				tickCtx, cancel := context.WithTimeout(hbCtx, 3*time.Second)
				if err := a.upsertHeartbeat(tickCtx, startedAt, "running"); err != nil && hbCtx.Err() == nil {
					a.logger.Warn("heartbeat update failed", "instance_id", a.cfg.InstanceID, "err", err)
				}
				cancel()
			}
		}
	}()

	schedCtx, schedCancel := context.WithCancel(context.Background())
	unsubRouting, fallbackSyncJob := worker.BindRoutingSnapshotSync(a.bus, a.router, a.cfg.Routing.SnapshotSyncInterval, a.logger)
	unsubPricing, fallbackPricingJob := worker.BindPricingSnapshotSync(a.bus, a.billingSvc, a.cfg.Routing.SnapshotSyncInterval, a.logger)
	unsubRBAC, fallbackRBACJob := worker.BindRBACSnapshotSync(a.bus, a.authSvc, a.cfg.Routing.SnapshotSyncInterval, a.logger)
	sched := worker.NewScheduler(a.logger)
	sched.Add(fallbackSyncJob)
	sched.Add(fallbackPricingJob)
	sched.Add(fallbackRBACJob)
	if a.commerceUC != nil {
		sched.Add(worker.NewSubscriptionResetJob(a.commerceUC, a.cfg.Commerce.SubscriptionResetInterval, a.logger))
	}
	if a.dbLimiter != nil {
		sched.Add(worker.Job{
			Name:     "rate_limit.prune_expired",
			Interval: 5 * time.Minute,
			Run: func(jobCtx context.Context) error {
				_, err := a.dbLimiter.PruneExpired(jobCtx)
				return err
			},
		})
	}
	if a.cfg.Observability.Archive.Enabled && a.obsLogSvc != nil {
		retainHot := a.cfg.Observability.Archive.RetainHot
		sched.Add(worker.NewObsLogArchiveJob(func(jobCtx context.Context) (int, error) {
			cutoff := time.Now().UTC().Add(-retainHot).UnixMilli()
			rep, err := a.obsLogSvc.Archive(jobCtx, cutoff, 200)
			return rep.Archived, err
		}, a.cfg.Observability.Archive.Interval, a.logger))
	}
	if a.cfg.Billing.Enabled {
		sched.Add(worker.NewReservationRecoveryJob(a.billingSvc, worker.RecoveryOptions{
			Interval:         a.cfg.Billing.RecoveryInterval,
			HeartbeatTimeout: a.cfg.Billing.HeartbeatTimeout,
			OnReport: func(rep billing.RecoveryReport) {
				if a.metrics != nil {
					a.metrics.AddStaleRecoveries("settled", rep.Settled)
					a.metrics.AddStaleRecoveries("released", rep.Released)
					a.metrics.AddStaleRecoveries("failed", rep.Failed)
				}
			},
			Logger: a.logger,
		}))
	}
	if a.cfg.Routing.ProbeInterval > 0 {
		sched.Add(worker.NewHealthProbeJob(a.router, worker.ProbeOptions{
			Interval:      a.cfg.Routing.ProbeInterval,
			OnlyUnhealthy: true,
			Logger:        a.logger,
		}))
	}
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(schedCtx)
	}()

	var pgListenDone chan struct{}
	if a.coreDB.Dialect() == db.DialectPostgres && a.cfg.MultiNode {
		pgListenDone = make(chan struct{})
		go func() {
			defer close(pgListenDone)
			_ = postgres.Listen(schedCtx, a.cfg.Database.DSN, a.cfg.Routing.PGNotifyChannel, func(payload string) {
				topic := strings.TrimSpace(payload)
				if topic == "" {
					topic = worker.TopicRouting
				}
				a.bus.Publish(schedCtx, topic, time.Now().UnixNano())
			})
		}()
	}

	serveErr := make(chan error, 1)
	go func() {
		err := a.httpServer.Serve(a.listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	a.ready.Store(true)
	if a.bannerOut != nil && !strings.EqualFold(strings.TrimSpace(a.cfg.LogFormat), "json") {
		mode := "prod"
		if DefaultDataDirName == ".tokenhub-dev" {
			mode = "dev"
		}
		gwURL := connectableHTTPURL(addr)
		dbDesc := string(a.coreDB.Dialect())
		if a.coreDB.Dialect() == db.DialectSQLite {
			dbDesc = fmt.Sprintf("sqlite (%s)", buildinfo.ShortenHome(a.cfg.Database.DSN))
		}
		cfgDesc := "zero-config defaults"
		if strings.TrimSpace(a.cfg.ConfigPath) != "" {
			cfgDesc = buildinfo.ShortenHome(a.cfg.ConfigPath)
		}
		buildinfo.PrintBanner(a.bannerOut, buildinfo.BannerOptions{
			Edition:   "Server Gateway",
			Mode:      mode,
			ColorMode: a.cfg.LogColor,
			Fields: []buildinfo.BannerField{
				{Label: "Gateway", Value: gwURL},
				{Label: "Admin UI", Value: gwURL + "/admin"},
				{Label: "Metrics", Value: gwURL + "/metrics"},
				{Label: "Database", Value: dbDesc},
				{Label: "Config", Value: cfgDesc},
			},
		})
	}
	a.logger.Info("tokenhub-server started",
		"instance_id", a.cfg.InstanceID,
		"addr", addr,
		"dialect", a.coreDB.Dialect(),
	)

	var runErr error
	select {
	case <-ctx.Done():
		// Graceful drain: flip /readyz to 503 immediately while keeping heartbeats alive.
		a.ready.Store(false)
		a.logger.Info("tokenhub-server draining", "instance_id", a.cfg.InstanceID, "grace", a.cfg.ShutdownGrace)
		drainCtx, drainCancel := context.WithTimeout(context.Background(), a.cfg.ShutdownGrace)
		if err := a.httpServer.Shutdown(drainCtx); err != nil {
			runErr = errors.Join(runErr, err)
		}
		drainCancel()
		runErr = errors.Join(runErr, <-serveErr)
	case err := <-serveErr:
		a.ready.Store(false)
		runErr = err
	}

	schedCancel()
	unsubRouting()
	unsubPricing()
	unsubRBAC()
	<-schedDone
	if pgListenDone != nil {
		<-pgListenDone
	}

	hbCancel()
	<-hbDone

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = a.upsertHeartbeat(stopCtx, startedAt, "stopped")
	stopCancel()

	runErr = errors.Join(runErr, a.Close())
	return runErr
}

// Close releases underlying listener, provider pool, and Core DB handles.
func (a *App) Close() error {
	var err error
	a.closeOnce.Do(func() {
		if a.listener != nil {
			_ = a.listener.Close()
		}
		if a.providerClient != nil {
			a.providerClient.CloseIdleConnections()
		}
		if a.coreDB != nil {
			err = errors.Join(err, a.coreDB.Close())
		}
	})
	return err
}

type compositeGatewayAuth struct {
	authSvc   *auth.Service
	staticKey string
}

func (a compositeGatewayAuth) Authenticate(ctx context.Context, r *http.Request) (gateway.Principal, error) {
	candidate := strings.TrimSpace(r.Header.Get("x-api-key"))
	if candidate == "" {
		candidate = strings.TrimSpace(r.Header.Get("x-goog-api-key"))
	}
	if candidate == "" {
		if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
			candidate = strings.TrimSpace(authz[7:])
		}
	}
	if candidate != "" && a.authSvc != nil && strings.HasPrefix(candidate, "th_") {
		p, err := a.authSvc.AuthenticateAPIToken(ctx, candidate, r.RemoteAddr, "")
		if err != nil {
			return gateway.Principal{}, gateway.ErrUnauthorized
		}
		return gateway.Principal{TenantID: p.TenantID, Group: p.GroupID}, nil
	}
	if a.staticKey != "" {
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(a.staticKey)) == 1 {
			return gateway.Principal{TenantID: "default", Group: "default"}, nil
		}
		if candidate != "" && a.authSvc != nil {
			if p, err := a.authSvc.AuthenticateAPIToken(ctx, candidate, r.RemoteAddr, ""); err == nil {
				return gateway.Principal{TenantID: p.TenantID, Group: p.GroupID}, nil
			}
		}
		return gateway.Principal{}, gateway.ErrUnauthorized
	}
	return gateway.Principal{TenantID: "default", Group: "default"}, nil
}

func (a *App) upsertHeartbeat(ctx context.Context, startedAt int64, status string) error {
	return a.coreDB.UpsertInstanceHeartbeat(ctx, db.InstanceHeartbeat{
		InstanceID:      a.cfg.InstanceID,
		Role:            "server",
		StartedAt:       startedAt,
		LastHeartbeatAt: time.Now().UTC().UnixMilli(),
		Status:          status,
	})
}

type obslogRelayAdapter struct {
	svc    *obslog.Service
	logger *slog.Logger
}

func (a obslogRelayAdapter) ObserveExecution(ctx context.Context, rec relay.ExecutionRecord) {
	attempts := make([]obslog.AttemptSummary, 0, len(rec.Attempts))
	for _, att := range rec.Attempts {
		attempts = append(attempts, obslog.AttemptSummary{
			AttemptID:    att.AttemptID,
			AttemptIndex: att.AttemptIndex,
			ChannelID:    att.ChannelID,
			ChannelName:  att.ChannelName,
			StatusCode:   att.StatusCode,
			Error:        att.Error,
		})
	}
	err := a.svc.Record(ctx, obslog.RecordInput{
		RequestID:        rec.RequestID,
		TraceID:          rec.TraceID,
		TenantID:         rec.TenantID,
		TokenID:          rec.TokenID,
		ChannelID:        rec.ChannelID,
		ChannelName:      rec.ChannelName,
		Protocol:         string(rec.Protocol),
		Model:            rec.Model,
		UpstreamModel:    rec.UpstreamModel,
		Method:           rec.Method,
		Path:             rec.Path,
		StatusCode:       rec.StatusCode,
		Streamed:         rec.Streamed,
		PartialStream:    rec.PartialStream,
		AttemptCount:     len(rec.Attempts),
		InputTokens:      rec.Usage.InputTokens,
		OutputTokens:     rec.Usage.OutputTokens,
		CacheReadTokens:  rec.Usage.CacheReadTokens,
		CacheWriteTokens: rec.Usage.CacheWrite5mTokens + rec.Usage.CacheWrite1hTokens,
		ReasoningTokens:  rec.Usage.ReasoningTokens,
		TTFTMs:           rec.TTFT.Milliseconds(),
		DurationMs:       rec.Duration.Milliseconds(),
		ErrorMessage:     rec.ErrorMessage,
		RequestHeaders:   rec.RequestHeaders,
		RequestBody:      rec.RequestBody,
		ResponseHeaders:  rec.ResponseHeaders,
		ResponseBody:     rec.ResponseBody,
		Attempts:         attempts,
		StartedAt:        rec.StartedAt.UTC().UnixMilli(),
		CompletedAt:      rec.CompletedAt.UTC().UnixMilli(),
	})
	if err != nil && a.logger != nil {
		a.logger.Warn("record observability log failed", "request_id", rec.RequestID, "err", err)
	}
}

type authAuditAdapter struct{ svc *audit.Service }

func (a authAuditAdapter) Record(ctx context.Context, ev auth.AuditEvent) error {
	_, _, err := a.svc.Record(ctx, toAuditEvent(ev))
	return err
}

func (a authAuditAdapter) RecordTx(ctx context.Context, tx db.Tx, ev auth.AuditEvent) error {
	_, err := a.svc.RecordTx(ctx, tx, toAuditEvent(ev))
	return err
}

func toAuditEvent(ev auth.AuditEvent) audit.Event {
	return audit.Event{
		Actor: audit.Actor{
			Type:      ev.Actor.Type,
			ID:        ev.Actor.ID,
			TenantID:  ev.Actor.TenantID,
			Role:      ev.Actor.Role,
			SessionID: ev.Actor.SessionID,
			ClientIP:  ev.Actor.ClientIP,
			UserAgent: ev.Actor.UserAgent,
		},
		Action:        ev.Action,
		ResourceType:  ev.ResourceType,
		ResourceID:    ev.ResourceID,
		After:         ev.After,
		Result:        ev.Result,
		ReasonCode:    ev.ReasonCode,
		HighFrequency: ev.HighFrequency,
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func connectableHTTPURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port)
}
