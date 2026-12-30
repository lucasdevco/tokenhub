package local

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/logging"
	"github.com/lucasdevco/tokenhub/internal/obslog"
)

const (
	StateStopped  = "stopped"
	StateStarting = "starting"
	StateRunning  = "running"
	StateStopping = "stopping"
	StateError    = "error"
)

const DefaultConfig = `active_provider = ""

[server]
host = "127.0.0.1"
port = 5601

[logging]
enabled = true
console = false
log_dir = "logs"
retention_days = 7
max_payload_bytes = 10485760
live_tail = true

[http_client]
proxy_from_environment = false

[webui]
host = "127.0.0.1"
port = 5602

[providers]
`

// Manager coordinates local configuration persistence, live provider switching,
// and dynamic start/stop/restart of the local proxy Runtime.
//
// Locking order: op serializes lifecycle and config mutations; mu protects
// short in-memory state reads (never held across disk/network I/O).
type Manager struct {
	Filename string
	logger   *slog.Logger

	op sync.Mutex
	mu sync.Mutex

	run            *Runtime
	obsStore       *db.Store
	obsSvc         *obslog.Service
	liveHub        *obslog.LiveHub
	state          string
	lastError      string
	activeHash     [32]byte
	address        string
	logDir         string
	activeProvider string
}

func NewManager(filename string) (*Manager, error) {
	return NewManagerWithLogger(filename, nil)
}

func NewManagerWithLogger(filename string, logger *slog.Logger) (*Manager, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return nil, err
	}
	if _, err := os.Stat(absolute); os.IsNotExist(err) {
		if err := os.WriteFile(absolute, []byte(DefaultConfig), 0600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = logging.NewLogger(logging.LoggerOptions{})
	}
	return &Manager{
		Filename: absolute,
		logger:   logger,
		liveHub:  obslog.NewLiveHub(true, DefaultMaxPayloadBytes),
		state:    StateStopped,
	}, nil
}

func (m *Manager) ConfigPath() string   { return m.Filename }
func (m *Manager) DatabasePath() string { return obslog.LocalDBPath(filepath.Dir(m.Filename)) }
func (m *Manager) LiveHub() *obslog.LiveHub {
	return m.liveHub
}

// ObsLog lazily opens the shared local SQLite observability service (tokenhub.db)
// so both the proxy Runtime and the loopback InspectorServer share one handle.
func (m *Manager) ObsLog() (*obslog.Service, error) {
	m.mu.Lock()
	if m.obsSvc != nil {
		svc := m.obsSvc
		m.mu.Unlock()
		return svc, nil
	}
	m.mu.Unlock()

	var archiveStore obslog.ObjectStore
	maxBytes := DefaultMaxPayloadBytes
	if cfg, err := LoadConfig(m.Filename); err == nil {
		if cfg.Logging.MaxPayloadBytes > 0 {
			maxBytes = cfg.Logging.MaxPayloadBytes
		}
		if cfg.Logging.Archive.Enabled {
			if fs, fsErr := obslog.NewFSObjectStore(cfg.Logging.Archive.Dir); fsErr == nil {
				archiveStore = fs
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.obsSvc != nil {
		return m.obsSvc, nil
	}
	store, svc, err := openLocalObsLog(context.Background(), m.DatabasePath(), archiveStore, maxBytes, m.liveHub.NotifyChange)
	if err != nil {
		return nil, err
	}
	m.obsStore = store
	m.obsSvc = svc
	return svc, nil
}

// Close stops the proxy runtime and releases the shared SQLite observability store.
func (m *Manager) Close() error {
	stopErr := m.Stop()
	m.mu.Lock()
	store := m.obsStore
	m.obsStore = nil
	m.obsSvc = nil
	m.mu.Unlock()
	if store != nil {
		if err := store.Close(); err != nil && stopErr == nil {
			return err
		}
	}
	return stopErr
}
func (m *Manager) Validate(data []byte) error {
	_, err := ParseConfig(data, m.Filename)
	return err
}

func (m *Manager) Status() Status {
	data, _ := os.ReadFile(m.Filename)

	m.mu.Lock()
	state, lastErr, address := m.state, m.lastError, m.address
	active, run, activeHash := m.activeProvider, m.run, m.activeHash
	m.mu.Unlock()

	if run == nil {
		var selection struct {
			ActiveProvider string `toml:"active_provider"`
		}
		_, _ = toml.Decode(string(data), &selection)
		active = selection.ActiveProvider
	}
	return Status{
		State:          state,
		Error:          lastErr,
		Pending:        state == StateRunning && sha256.Sum256(data) != activeHash,
		Address:        address,
		ConfigFile:     m.Filename,
		ActiveProvider: active,
	}
}

func (m *Manager) Start() error {
	m.op.Lock()
	defer m.op.Unlock()
	return m.startLocked()
}

func (m *Manager) Stop() error {
	m.op.Lock()
	defer m.op.Unlock()
	return m.stopLocked()
}

func (m *Manager) Restart() error {
	m.op.Lock()
	defer m.op.Unlock()
	if err := m.stopLocked(); err != nil {
		return err
	}
	return m.startLocked()
}

func (m *Manager) Save(data []byte) error {
	m.op.Lock()
	defer m.op.Unlock()
	if err := m.Validate(data); err != nil {
		return err
	}
	return AtomicWrite(m.Filename, data)
}

// LogDirectory follows the last successful proxy run, including after stopping.
// A saved new directory becomes active when the next proxy run starts.
func (m *Manager) LogDirectory() (string, error) {
	m.mu.Lock()
	dir := m.logDir
	m.mu.Unlock()
	if dir != "" {
		return dir, nil
	}
	data, err := os.ReadFile(m.Filename)
	if err != nil {
		return "", err
	}
	var cfg Config
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return "", err
	}
	dir = cfg.Logging.LogDir
	if dir == "" {
		dir = "logs"
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(m.Filename), dir)
	}
	return dir, nil
}

func (m *Manager) ReadProviders() (ProviderCatalog, error) {
	m.op.Lock()
	defer m.op.Unlock()
	data, err := os.ReadFile(m.Filename)
	if err != nil {
		return ProviderCatalog{Services: []ProviderView{}}, err
	}
	return buildProviderCatalog(data, m.Status())
}

// SelectProvider persists and applies only active_provider selection; other
// pending configuration edits still require an explicit Restart.
func (m *Manager) SelectProvider(name, expectedVersion string) error {
	m.op.Lock()
	defer m.op.Unlock()

	data, err := os.ReadFile(m.Filename)
	if err != nil {
		return err
	}
	if configVersion(data) != expectedVersion {
		return fmt.Errorf("configuration was modified; reload before switching")
	}
	if run, activeHash := m.currentRun(); run != nil && sha256.Sum256(data) != activeHash {
		return fmt.Errorf("configuration changes are pending; restart the proxy before switching providers")
	}
	if err := m.Validate(data); err != nil {
		return err
	}

	doc, err := decodeTOMLDoc(data)
	if err != nil {
		return err
	}
	doc["active_provider"] = name
	updated, err := doc.encode()
	if err != nil {
		return err
	}
	if err := m.Validate(updated); err != nil {
		return err
	}

	return m.commitAndApply(data, updated, name, func(run *Runtime) error {
		return run.gateway.SelectProvider(context.Background(), name)
	})
}

// ChangeProvider edits only the requested provider and hot-applies immutable
// routing targets after atomic persistence. Pending non-provider edits are rejected.
func (m *Manager) ChangeProvider(change ProviderChange) (ProviderCatalog, error) {
	m.op.Lock()
	defer m.op.Unlock()

	data, err := os.ReadFile(m.Filename)
	if err != nil {
		return ProviderCatalog{Services: []ProviderView{}}, err
	}
	catalog, err := buildProviderCatalog(data, m.Status())
	if err != nil {
		return catalog, err
	}
	if change.Version != catalog.Version {
		return catalog, ErrProviderConflict
	}
	if catalog.Status.Pending {
		return catalog, fmt.Errorf("other configuration changes are pending; restart the proxy before editing providers")
	}

	doc, err := decodeTOMLDoc(data)
	if err != nil {
		return catalog, err
	}
	if err := applyProviderChange(doc, catalog, change); err != nil {
		return catalog, err
	}
	updated, err := doc.encode()
	if err != nil {
		return catalog, err
	}
	cfg, err := ParseConfig(updated, m.Filename)
	if err != nil {
		return catalog, err
	}

	err = m.commitAndApply(data, updated, cfg.ActiveProvider, func(run *Runtime) error {
		if anyLoggingEnabled(cfg) && run.obsSvc == nil {
			svc, obsErr := m.ObsLog()
			if obsErr != nil {
				return obsErr
			}
			run.obsSvc = svc
			run.liveHub = m.liveHub
		}
		return run.gateway.ReplaceProviders(context.Background(), cfg, run.obsSvc, run.liveHub)
	})
	if err != nil {
		return catalog, err
	}
	return buildProviderCatalog(updated, m.Status())
}

// --- Internal lifecycle & persistence helpers ---

func (m *Manager) startLocked() error {
	if run, _ := m.currentRun(); run != nil {
		return nil
	}
	m.setState(StateStarting, nil)

	data, err := os.ReadFile(m.Filename)
	if err != nil {
		m.setState(StateError, err)
		return err
	}
	cfg, err := ParseConfig(data, m.Filename)
	if err != nil {
		m.setState(StateError, err)
		return err
	}
	var sharedObs *obslog.Service
	if anyLoggingEnabled(cfg) {
		sharedObs, err = m.ObsLog()
		if err != nil {
			m.setState(StateError, err)
			return err
		}
	}
	run, err := startRuntime(context.Background(), cfg, sharedObs, m.liveHub, m.logger)
	if err != nil {
		m.setState(StateError, err)
		return err
	}

	m.mu.Lock()
	m.run = run
	m.logDir = cfg.Logging.LogDir
	m.activeHash = sha256.Sum256(data)
	m.activeProvider = cfg.ActiveProvider
	m.state = StateRunning
	if cfg.Server != nil {
		m.address = proxyURL(cfg.Server.Host, cfg.Server.Port)
	}
	m.mu.Unlock()

	go m.watchRuntimeErrors(run)
	return nil
}

func (m *Manager) stopLocked() error {
	run, _ := m.currentRun()
	if run == nil {
		m.setState(StateStopped, nil)
		return nil
	}
	m.setState(StateStopping, nil)
	err := run.Stop()
	m.mu.Lock()
	m.run = nil
	m.address = ""
	m.mu.Unlock()
	m.setState(StateStopped, err)
	return err
}

func (m *Manager) watchRuntimeErrors(run *Runtime) {
	select {
	case err := <-run.Errors:
		m.op.Lock()
		if cur, _ := m.currentRun(); cur == run {
			_ = m.stopLocked()
			m.setState(StateError, err)
		}
		m.op.Unlock()
	case <-run.done:
	}
}

func (m *Manager) commitAndApply(previous, updated []byte, activeProvider string, apply func(*Runtime) error) error {
	if err := AtomicWrite(m.Filename, updated); err != nil {
		return err
	}
	run, _ := m.currentRun()
	if run != nil {
		if err := apply(run); err != nil {
			if restoreErr := AtomicWrite(m.Filename, previous); restoreErr != nil {
				return fmt.Errorf("%v; failed to restore configuration: %w", err, restoreErr)
			}
			return err
		}
	}
	m.mu.Lock()
	m.activeProvider = activeProvider
	if m.run != nil {
		m.activeHash = sha256.Sum256(updated)
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) currentRun() (*Runtime, [32]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.run, m.activeHash
}

func (m *Manager) setState(state string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = state
	m.lastError = ""
	if err != nil {
		m.lastError = err.Error()
		m.logger.Warn("proxy state transition error", "state", state, "err", err)
	}
}

// AtomicWrite keeps the last valid file intact until the replacement is flushed.
func AtomicWrite(filename string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(filename), ".tokenhub-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(name, filename)
}

// proxyURL returns a connectable URL, rather than a wildcard bind address.
func proxyURL(host string, port int) string {
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}
