// Package local wires the local observer CLI and macOS desktop menu-bar edition:
// config.toml as the single configuration source of truth, SQLite capture index,
// dynamically controllable proxy listener, loopback inspector server, and
// localdist web UI. It never imports server-only packages (postgres, auth,
// billing, audit, admin, or serverdist).
package local

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lucasdevco/tokenhub/internal/infra/buildinfo"
	"github.com/lucasdevco/tokenhub/internal/infra/logging"
	"github.com/lucasdevco/tokenhub/internal/transport/inspector"
	"github.com/lucasdevco/tokenhub/web/localdist"
)

type Status = inspector.Status
type ProviderAccount = inspector.ProviderAccount
type ProviderView = inspector.ProviderView
type ProviderCatalog = inspector.ProviderCatalog
type ProviderChange = inspector.ProviderChange
type Preferences = inspector.Preferences
type InspectorOptions = inspector.Options
type InspectorServer = inspector.Server

var ErrProviderConflict = inspector.ErrProviderConflict

// AppOptions configures the local CLI edition lifecycle facade.
type AppOptions struct {
	ConfigPath       string
	ListenAddress    string
	LogFormat        string
	LogColor         string
	Logger           *slog.Logger
	BannerOutput     io.Writer
	InspectorOptions InspectorOptions
}

// App owns the full lifecycle of cmd/tokenhub: program log file, structured logger,
// proxy Manager, and loopback InspectorServer.
type App struct {
	logger     *slog.Logger
	programLog *os.File
	manager    *Manager
	inspector  *InspectorServer
	bannerOut  io.Writer
	configPath string
	logFormat  string
	logColor   string
	closeOnce  sync.Once
}

// NewApp initializes the local observer edition without starting the proxy or
// blocking on the inspector listener yet.
func NewApp(opts AppOptions) (*App, error) {
	cfgPath := strings.TrimSpace(opts.ConfigPath)
	if cfgPath == "" {
		cfgPath = DefaultConfigPath()
	}
	listenAddr := strings.TrimSpace(opts.ListenAddress)
	if listenAddr == "" {
		listenAddr = strings.TrimSpace(opts.InspectorOptions.Address)
	}
	if listenAddr == "" {
		listenAddr = "127.0.0.1:5602"
	}

	var logFile *os.File
	var fileOut io.Writer
	if f, err := openProgramLogFile(cfgPath); err == nil {
		logFile = f
		fileOut = f
	}

	logger := opts.Logger
	if logger == nil {
		logger = logging.NewLogger(logging.LoggerOptions{
			Format:     opts.LogFormat,
			Color:      opts.LogColor,
			Output:     os.Stderr,
			FileOutput: fileOut,
		})
	}
	if logFile != nil {
		logger.Info("tokenhub starting", "program_log", logFile.Name())
	}

	manager, err := NewManagerWithLogger(cfgPath, logger)
	if err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, err
	}

	inspOpts := opts.InspectorOptions
	inspOpts.Address = listenAddr
	insp, err := NewInspectorServer(manager, inspOpts)
	if err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, err
	}

	return &App{
		logger:     logger,
		programLog: logFile,
		manager:    manager,
		inspector:  insp,
		bannerOut:  opts.BannerOutput,
		configPath: manager.Filename,
		logFormat:  opts.LogFormat,
		logColor:   opts.LogColor,
	}, nil
}

func (a *App) Manager() *Manager           { return a.manager }
func (a *App) Inspector() *InspectorServer { return a.inspector }
func (a *App) URL() string                 { return a.inspector.URL }

// Run starts the local proxy (best-effort so configuration errors can be fixed
// in Settings) and serves the loopback inspector until ctx is canceled or Serve fails.
func (a *App) Run(ctx context.Context) error {
	if err := a.manager.Start(); err != nil {
		a.logger.Warn("proxy failed to start; fix configuration in Settings and restart", "err", err)
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- a.inspector.Serve()
	}()

	st := a.manager.Status()
	if a.bannerOut != nil && !strings.EqualFold(strings.TrimSpace(a.logFormat), "json") {
		mode := "prod"
		if DefaultDataDirName == ".tokenhub-dev" {
			mode = "dev"
		}
		proxyVal := st.Address
		if st.State != StateRunning || proxyVal == "" {
			proxyVal = "stopped (check Settings)"
		}
		buildinfo.PrintBanner(a.bannerOut, buildinfo.BannerOptions{
			Edition:   "Local Observer",
			Mode:      mode,
			ColorMode: a.logColor,
			Fields: []buildinfo.BannerField{
				{Label: "Proxy", Value: proxyVal},
				{Label: "Settings", Value: a.inspector.URL + "/settings"},
				{Label: "Logs", Value: a.inspector.URL + "/logs/"},
				{Label: "Config", Value: buildinfo.ShortenHome(a.configPath)},
			},
		})
	}
	if st.State == StateRunning {
		a.logger.Info("proxy ready", "proxy_url", st.Address)
	}
	a.logger.Info("inspector ready",
		"settings_url", a.inspector.URL+"/settings",
		"logs_url", a.inspector.URL+"/logs/",
	)

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		runErr = err
	}

	closeErr := a.Close()
	if runErr == nil {
		select {
		case err := <-serveErr:
			runErr = err
		default:
		}
	}
	return errors.Join(runErr, closeErr)
}

// Close stops the loopback inspector, drains the proxy, and closes app.log.
func (a *App) Close() error {
	var result error
	a.closeOnce.Do(func() {
		if a.inspector != nil {
			result = errors.Join(result, a.inspector.Close())
		}
		if a.manager != nil {
			result = errors.Join(result, a.manager.Close())
		}
		if a.programLog != nil {
			result = errors.Join(result, a.programLog.Close())
		}
	})
	return result
}

// NewInspectorServer creates the loopback management & log viewer HTTP server
// wired with the local embedded UI.
func NewInspectorServer(manager *Manager, opts InspectorOptions) (*InspectorServer, error) {
	if opts.UIHandler == nil {
		opts.UIHandler = localdist.Handler()
	}
	return inspector.New(manager, opts)
}

// OpenProgramLog opens app.log beside configFile and attaches it to the standard
// logger (used by the desktop shell). Callers must close the returned file on exit.
func OpenProgramLog(configFile string) (*os.File, error) {
	file, err := openProgramLogFile(configFile)
	if err != nil {
		return nil, err
	}
	log.SetOutput(io.MultiWriter(os.Stderr, file))
	log.Printf("TokenHub starting; program log: %s", file.Name())
	return file, nil
}

func openProgramLogFile(configFile string) (*os.File, error) {
	filename, err := filepath.Abs(filepath.Join(filepath.Dir(configFile), "app.log"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		return nil, err
	}
	return os.OpenFile(filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
}
