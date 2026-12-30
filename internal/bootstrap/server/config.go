// Package server wires the multi-tenant server gateway binary (cmd/tokenhub-server):
// PostgreSQL or SQLite Core DB, instance heartbeats, graceful drain, observability log APIs,
// and serverdist web console.
package server

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/logging"
	"github.com/lucasdevco/tokenhub/internal/protocol"
)

// Config holds runtime configuration for cmd/tokenhub-server.
type Config struct {
	ConfigPath    string           `toml:"-"`
	Listen        string           `toml:"listen"`
	InstanceID    string           `toml:"instance_id"`
	MultiNode     bool             `toml:"multi_node"`
	ShutdownGrace time.Duration    `toml:"shutdown_grace"`
	LogFormat     string           `toml:"log_format"`
	LogColor      string           `toml:"log_color"`
	Database      DatabaseConfig      `toml:"database"`
	Observability ObservabilityConfig `toml:"observability"`
	Gateway       GatewayConfig       `toml:"gateway"`
	Routing       RoutingConfig    `toml:"routing"`
	Billing       BillingConfig    `toml:"billing"`
	RateLimit     RateLimitConfig  `toml:"rate_limit"`
	Admin         AdminConfig      `toml:"admin"`
	Commerce      CommerceConfig   `toml:"commerce"`
	Upstreams     []UpstreamConfig `toml:"upstreams"`
}

type AdminConfig struct {
	JWTSecret       string        `toml:"jwt_secret"`
	SessionTTL      time.Duration `toml:"session_ttl"`
	ReauthMaxAge    time.Duration `toml:"reauth_max_age"`
	BootstrapUser   string        `toml:"bootstrap_user"`
	BootstrapPass   string        `toml:"bootstrap_pass"`
	BootstrapTenant string        `toml:"bootstrap_tenant"`
}

type CommerceConfig struct {
	WebhookSecrets            map[string]string `toml:"webhook_secrets"`
	SubscriptionResetInterval time.Duration     `toml:"subscription_reset_interval"`
}

type BillingConfig struct {
	Enabled              bool                 `toml:"enabled"`
	MaxStreamDuration    time.Duration        `toml:"max_stream_duration"`
	HeartbeatTimeout     time.Duration        `toml:"heartbeat_timeout"`
	RecoveryInterval     time.Duration        `toml:"recovery_interval"`
	MaxSingleChargeUnits int64                `toml:"max_single_charge_units"`
	DefaultPrices        []billing.ModelPrice `toml:"default_prices"`
}

type RateLimitConfig struct {
	RPM     int64  `toml:"rpm"`
	TPM     int64  `toml:"tpm"`
	Backend string `toml:"backend"` // "memory" or "db" (defaults to "db" when multi_node=true)
}

type RoutingConfig struct {
	ProbeInterval        time.Duration `toml:"probe_interval"`
	SnapshotSyncInterval time.Duration `toml:"snapshot_sync_interval"`
	PGNotifyChannel      string        `toml:"pg_notify_channel"`
}

type GatewayConfig struct {
	MaxBodyBytes int64  `toml:"max_body_bytes"`
	APIKey       string `toml:"api_key"`
	ProxyURL     string `toml:"proxy_url"`
}

type UpstreamConfig struct {
	ID           string            `toml:"id"`
	Name         string            `toml:"name"`
	Format       string            `toml:"format"` // openai_chat, openai_responses, anthropic_messages, gemini, passthrough
	BaseURL      string            `toml:"base_url"`
	APIKey       string            `toml:"api_key"`
	AuthHeader   string            `toml:"auth_header"`
	Models       []string          `toml:"models"`
	ModelMapping map[string]string `toml:"model_mapping"`
	Priority     int               `toml:"priority"`
	ProxyEnabled *bool             `toml:"proxy_enabled"`
}

type DatabaseConfig struct {
	Driver          string        `toml:"driver"` // "sqlite" or "postgres"
	DSN             string        `toml:"dsn"`
	MaxOpenConns    int           `toml:"max_open_conns"`
	MaxIdleConns    int           `toml:"max_idle_conns"`
	ConnMaxLifetime time.Duration `toml:"conn_max_lifetime"`
	ConnMaxIdleTime time.Duration `toml:"conn_max_idle_time"`
}

type ObservabilityConfig struct {
	Enabled         *bool         `toml:"enabled"`
	CapturePayloads *bool         `toml:"capture_payloads"`
	MaxPayloadBytes int           `toml:"max_payload_bytes"`
	Archive         ArchiveConfig `toml:"archive"`
}

type ArchiveConfig struct {
	Enabled     bool          `toml:"enabled"`
	Backend     string        `toml:"backend"` // "fs" (single-node default) or "s3"
	Dir         string        `toml:"dir"`
	Interval    time.Duration `toml:"interval"`
	RetainHot   time.Duration `toml:"retain_hot"`
	S3Endpoint  string        `toml:"s3_endpoint"`
	S3Bucket    string        `toml:"s3_bucket"`
	S3Region    string        `toml:"s3_region"`
	S3AccessKey string        `toml:"s3_access_key"`
	S3SecretKey string        `toml:"s3_secret_key"`
}

func (o ObservabilityConfig) isEnabled() bool {
	return o.Enabled == nil || *o.Enabled
}

func (o ObservabilityConfig) shouldCapturePayloads() bool {
	return o.CapturePayloads == nil || *o.CapturePayloads
}

// DefaultDataDirName defaults to ".tokenhub-dev" for local development.
// Production builds override it via:
//
//	-ldflags "-X github.com/lucasdevco/tokenhub/internal/bootstrap/server.DefaultDataDirName=.tokenhub"
var DefaultDataDirName = ".tokenhub-dev"

// DefaultDataDir returns the default data directory for single-node server mode.
func DefaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return DefaultDataDirName
	}
	return filepath.Join(home, DefaultDataDirName)
}

// DefaultConfigPath returns the default TOML config path inside DefaultDataDir.
func DefaultConfigPath() string {
	return filepath.Join(DefaultDataDir(), "server.toml")
}

// ResolveDefaultConfigPath prefers ./server.toml in the current working
// directory, then DefaultConfigPath (~/.tokenhub-dev/server.toml in dev or
// ~/.tokenhub/server.toml in production), returning "" if neither exists.
func ResolveDefaultConfigPath() string {
	if info, err := os.Stat("server.toml"); err == nil && !info.IsDir() {
		if abs, err := filepath.Abs("server.toml"); err == nil {
			return abs
		}
		return "server.toml"
	}
	fallback := DefaultConfigPath()
	if info, err := os.Stat(fallback); err == nil && !info.IsDir() {
		return fallback
	}
	return ""
}

// DefaultConfig returns a valid single-node SQLite server configuration.
func DefaultConfig() Config {
	return Config{
		Listen:        "127.0.0.1:8080",
		ShutdownGrace: 30 * time.Second,
		LogFormat:     "text",
		LogColor:      "auto",
		Database: DatabaseConfig{
			Driver: "sqlite",
			DSN:    filepath.Join(DefaultDataDir(), "tokenhub-server.db"),
		},
	}
}

// ParseConfig decodes TOML bytes with strict unknown-field checking, applies
// TOKENHUB_* environment overrides, normalizes defaults, and validates the result.
func ParseConfig(data []byte) (Config, error) {
	return parseConfig(data, "")
}

// LoadConfig reads an optional TOML file and overlays TOKENHUB_* environment variables.
func LoadConfig(configPath string) (Config, error) {
	var data []byte
	if strings.TrimSpace(configPath) != "" {
		var err error
		data, err = os.ReadFile(configPath)
		if err != nil {
			return Config{}, fmt.Errorf("server config: read %s: %w", configPath, err)
		}
	}
	cfg, err := parseConfig(data, configPath)
	if err != nil {
		return Config{}, err
	}
	cfg.ConfigPath = strings.TrimSpace(configPath)
	return cfg, nil
}

func parseConfig(data []byte, source string) (Config, error) {
	cfg := DefaultConfig()
	if len(bytes.TrimSpace(data)) > 0 {
		if err := decodeTOML(data, &cfg); err != nil {
			if source != "" {
				return Config{}, fmt.Errorf("server config: parse %s: %w", source, err)
			}
			return Config{}, fmt.Errorf("server config: parse: %w", err)
		}
	}
	if err := applyEnvOverrides(&cfg); err != nil {
		return Config{}, err
	}
	cfg.normalize()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodeTOML(data []byte, dst *Config) error {
	md, err := toml.Decode(string(data), dst)
	if err != nil {
		return err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return fmt.Errorf("unknown field(s): %s", strings.Join(keys, ", "))
	}
	return nil
}

func applyEnvOverrides(cfg *Config) error {
	var errs []error

	envString("TOKENHUB_LISTEN", &cfg.Listen)
	envString("TOKENHUB_INSTANCE_ID", &cfg.InstanceID)
	envBool("TOKENHUB_MULTI_NODE", &cfg.MultiNode, &errs)
	envDuration("TOKENHUB_SHUTDOWN_GRACE", &cfg.ShutdownGrace, &errs)
	envString("TOKENHUB_LOG_FORMAT", &cfg.LogFormat)
	envString("TOKENHUB_LOG_COLOR", &cfg.LogColor)
	envString("TOKENHUB_DB_DRIVER", &cfg.Database.Driver)
	envString("TOKENHUB_DB_DSN", &cfg.Database.DSN)
	envInt("TOKENHUB_DB_MAX_OPEN_CONNS", &cfg.Database.MaxOpenConns, &errs)
	envInt("TOKENHUB_DB_MAX_IDLE_CONNS", &cfg.Database.MaxIdleConns, &errs)
	envBool("TOKENHUB_OBS_ARCHIVE_ENABLED", &cfg.Observability.Archive.Enabled, &errs)
	envString("TOKENHUB_OBS_ARCHIVE_BACKEND", &cfg.Observability.Archive.Backend)
	envString("TOKENHUB_OBS_ARCHIVE_DIR", &cfg.Observability.Archive.Dir)
	envString("TOKENHUB_OBS_S3_ENDPOINT", &cfg.Observability.Archive.S3Endpoint)
	envString("TOKENHUB_OBS_S3_BUCKET", &cfg.Observability.Archive.S3Bucket)
	envString("TOKENHUB_OBS_S3_REGION", &cfg.Observability.Archive.S3Region)
	envString("TOKENHUB_OBS_S3_ACCESS_KEY", &cfg.Observability.Archive.S3AccessKey)
	envString("TOKENHUB_OBS_S3_SECRET_KEY", &cfg.Observability.Archive.S3SecretKey)
	envString("TOKENHUB_RATE_LIMIT_BACKEND", &cfg.RateLimit.Backend)
	envBool("TOKENHUB_BILLING_ENABLED", &cfg.Billing.Enabled, &errs)
	envString("TOKENHUB_JWT_SECRET", &cfg.Admin.JWTSecret)
	envString("TOKENHUB_ADMIN_USER", &cfg.Admin.BootstrapUser)
	envString("TOKENHUB_ADMIN_PASS", &cfg.Admin.BootstrapPass)

	if v := strings.TrimSpace(os.Getenv("TOKENHUB_WEBHOOK_SECRET")); v != "" {
		if cfg.Commerce.WebhookSecrets == nil {
			cfg.Commerce.WebhookSecrets = map[string]string{}
		}
		cfg.Commerce.WebhookSecrets["default"] = v
	}

	return errors.Join(errs...)
}

func envString(name string, dst *string) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		*dst = v
	}
}

func envBool(name string, dst *bool, errs *[]error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("server config: invalid %s %q: %w", name, v, err))
		return
	}
	*dst = parsed
}

func envInt(name string, dst *int, errs *[]error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("server config: invalid %s %q: %w", name, v, err))
		return
	}
	*dst = parsed
}

func envDuration(name string, dst *time.Duration, errs *[]error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return
	}
	parsed, err := time.ParseDuration(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("server config: invalid %s %q: %w", name, v, err))
		return
	}
	*dst = parsed
}

func (c *Config) normalize() {
	c.Listen = strings.TrimSpace(c.Listen)
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	c.InstanceID = strings.TrimSpace(c.InstanceID)
	if c.InstanceID == "" {
		c.InstanceID = "srv-" + uuid.NewString()
	}
	if c.ShutdownGrace == 0 {
		c.ShutdownGrace = 30 * time.Second
	}
	c.LogFormat = strings.ToLower(strings.TrimSpace(c.LogFormat))
	if c.LogFormat == "" {
		c.LogFormat = "text"
	}
	c.LogColor = strings.ToLower(strings.TrimSpace(c.LogColor))
	if c.LogColor == "" {
		c.LogColor = "auto"
	}
	c.Database.Driver = strings.ToLower(strings.TrimSpace(c.Database.Driver))
	if c.Database.Driver == "" {
		c.Database.Driver = "sqlite"
	}
	c.Database.DSN = strings.TrimSpace(c.Database.DSN)
	if c.Database.Driver == "sqlite" && c.Database.DSN == "" {
		c.Database.DSN = filepath.Join(DefaultDataDir(), "tokenhub-server.db")
	}
	if c.Observability.MaxPayloadBytes <= 0 {
		c.Observability.MaxPayloadBytes = 256 << 10
	}
	c.Observability.Archive.Backend = strings.ToLower(strings.TrimSpace(c.Observability.Archive.Backend))
	if c.Observability.Archive.Backend == "" {
		if c.MultiNode {
			c.Observability.Archive.Backend = "s3"
		} else {
			c.Observability.Archive.Backend = "fs"
		}
	}
	c.Observability.Archive.Dir = strings.TrimSpace(c.Observability.Archive.Dir)
	if c.Observability.Archive.Backend == "fs" && c.Observability.Archive.Dir == "" {
		if c.Database.Driver == "sqlite" && c.Database.DSN != "" && c.Database.DSN != ":memory:" {
			c.Observability.Archive.Dir = filepath.Join(filepath.Dir(c.Database.DSN), "archives")
		} else {
			c.Observability.Archive.Dir = "archives"
		}
	}
	if c.Observability.Archive.Interval == 0 {
		c.Observability.Archive.Interval = 5 * time.Minute
	}
	c.Observability.Archive.S3Endpoint = strings.TrimSpace(c.Observability.Archive.S3Endpoint)
	c.Observability.Archive.S3Bucket = strings.TrimSpace(c.Observability.Archive.S3Bucket)
	c.Observability.Archive.S3Region = strings.TrimSpace(c.Observability.Archive.S3Region)
	if c.Observability.Archive.S3Region == "" {
		c.Observability.Archive.S3Region = "us-east-1"
	}
	c.Gateway.APIKey = strings.TrimSpace(c.Gateway.APIKey)
	c.Gateway.ProxyURL = strings.TrimSpace(c.Gateway.ProxyURL)
	if c.Routing.SnapshotSyncInterval == 0 {
		c.Routing.SnapshotSyncInterval = 60 * time.Second
	}
	c.Routing.PGNotifyChannel = strings.TrimSpace(c.Routing.PGNotifyChannel)
	if c.Routing.PGNotifyChannel == "" {
		c.Routing.PGNotifyChannel = "tokenhub_config"
	}
	if c.Billing.RecoveryInterval == 0 {
		c.Billing.RecoveryInterval = 15 * time.Second
	}
	if c.Billing.HeartbeatTimeout == 0 {
		c.Billing.HeartbeatTimeout = 30 * time.Second
	}
	c.RateLimit.Backend = strings.ToLower(strings.TrimSpace(c.RateLimit.Backend))
	if c.RateLimit.Backend == "" {
		if c.MultiNode {
			c.RateLimit.Backend = "db"
		} else {
			c.RateLimit.Backend = "memory"
		}
	}
	c.Admin.BootstrapUser = strings.TrimSpace(c.Admin.BootstrapUser)
	c.Admin.BootstrapPass = strings.TrimSpace(c.Admin.BootstrapPass)
	c.Admin.BootstrapTenant = strings.TrimSpace(c.Admin.BootstrapTenant)
	for i := range c.Upstreams {
		c.Upstreams[i].ID = strings.TrimSpace(c.Upstreams[i].ID)
		if c.Upstreams[i].ID == "" {
			c.Upstreams[i].ID = fmt.Sprintf("upstream-%d", i+1)
		}
		c.Upstreams[i].Name = strings.TrimSpace(c.Upstreams[i].Name)
		if c.Upstreams[i].Name == "" {
			c.Upstreams[i].Name = c.Upstreams[i].ID
		}
		c.Upstreams[i].Format = strings.TrimSpace(c.Upstreams[i].Format)
		if c.Upstreams[i].Format == "" {
			c.Upstreams[i].Format = string(protocol.FormatOpenAIChat)
		}
		c.Upstreams[i].BaseURL = strings.TrimSpace(c.Upstreams[i].BaseURL)
	}
}

// Validate enforces ARCHITECTURE.md Section 5 deployment safety invariants and
// aggregates all configuration errors via errors.Join.
func (c Config) Validate() error {
	var errs []error

	if err := validateListenAddress(c.Listen); err != nil {
		errs = append(errs, err)
	}
	if c.ShutdownGrace <= 0 {
		errs = append(errs, fmt.Errorf("server config: shutdown_grace must be positive (got %s)", c.ShutdownGrace))
	}
	switch c.LogFormat {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf("server config: unsupported log_format %q (expected json or text)", c.LogFormat))
	}
	if !logging.ValidColorMode(c.LogColor) {
		errs = append(errs, fmt.Errorf("server config: unsupported log_color %q (expected auto, always, or never)", c.LogColor))
	}

	errs = append(errs, c.Database.validate())
	if c.Database.Driver == "sqlite" && c.MultiNode {
		errs = append(errs, errors.New("server config: sqlite does not support multi-node deployment; use postgres"))
	}

	errs = append(errs,
		c.Gateway.validate(),
		c.Routing.validate(),
		c.Billing.validate(),
		c.RateLimit.validate(),
		c.Observability.validate(c.MultiNode),
		c.Admin.validate(),
		c.Commerce.validate(),
	)

	seenUpstreams := make(map[string]struct{}, len(c.Upstreams))
	for i, u := range c.Upstreams {
		errs = append(errs, u.validate(i))
		if u.ID != "" {
			if _, exists := seenUpstreams[u.ID]; exists {
				errs = append(errs, fmt.Errorf("server config: upstreams[%d].id %q is duplicated", i, u.ID))
			}
			seenUpstreams[u.ID] = struct{}{}
		}
	}

	return errors.Join(errs...)
}

func validateListenAddress(addr string) error {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("server config: invalid listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("server config: invalid listen port in %q (expected 0-65535)", addr)
	}
	return nil
}

func (d DatabaseConfig) validate() error {
	var errs []error
	switch d.Driver {
	case "sqlite", "postgres":
	default:
		errs = append(errs, fmt.Errorf("server config: unsupported database.driver %q (expected sqlite or postgres)", d.Driver))
	}
	if strings.TrimSpace(d.DSN) == "" {
		errs = append(errs, errors.New("server config: database.dsn must not be empty"))
	}
	if d.MaxOpenConns < 0 {
		errs = append(errs, fmt.Errorf("server config: database.max_open_conns must be >= 0 (got %d)", d.MaxOpenConns))
	}
	if d.MaxIdleConns < 0 {
		errs = append(errs, fmt.Errorf("server config: database.max_idle_conns must be >= 0 (got %d)", d.MaxIdleConns))
	}
	if d.ConnMaxLifetime < 0 {
		errs = append(errs, fmt.Errorf("server config: database.conn_max_lifetime must be >= 0 (got %s)", d.ConnMaxLifetime))
	}
	if d.ConnMaxIdleTime < 0 {
		errs = append(errs, fmt.Errorf("server config: database.conn_max_idle_time must be >= 0 (got %s)", d.ConnMaxIdleTime))
	}
	return errors.Join(errs...)
}

func (g GatewayConfig) validate() error {
	var errs []error
	if g.MaxBodyBytes < 0 {
		errs = append(errs, fmt.Errorf("server config: gateway.max_body_bytes must be >= 0 (got %d)", g.MaxBodyBytes))
	}
	if g.ProxyURL != "" {
		parsed, err := url.Parse(g.ProxyURL)
		if err != nil || parsed.Host == "" {
			errs = append(errs, fmt.Errorf("server config: gateway.proxy_url %q is invalid", g.ProxyURL))
		} else {
			switch strings.ToLower(parsed.Scheme) {
			case "http", "https", "socks5", "socks5h":
			default:
				errs = append(errs, fmt.Errorf("server config: gateway.proxy_url %q uses unsupported scheme %q", g.ProxyURL, parsed.Scheme))
			}
		}
	}
	return errors.Join(errs...)
}

func (r RoutingConfig) validate() error {
	var errs []error
	if r.ProbeInterval < 0 {
		errs = append(errs, fmt.Errorf("server config: routing.probe_interval must be >= 0 (got %s)", r.ProbeInterval))
	}
	if r.SnapshotSyncInterval <= 0 {
		errs = append(errs, fmt.Errorf("server config: routing.snapshot_sync_interval must be positive (got %s)", r.SnapshotSyncInterval))
	}
	return errors.Join(errs...)
}

func (b BillingConfig) validate() error {
	var errs []error
	if b.MaxStreamDuration < 0 {
		errs = append(errs, fmt.Errorf("server config: billing.max_stream_duration must be >= 0 (got %s)", b.MaxStreamDuration))
	}
	if b.HeartbeatTimeout <= 0 {
		errs = append(errs, fmt.Errorf("server config: billing.heartbeat_timeout must be positive (got %s)", b.HeartbeatTimeout))
	}
	if b.RecoveryInterval <= 0 {
		errs = append(errs, fmt.Errorf("server config: billing.recovery_interval must be positive (got %s)", b.RecoveryInterval))
	}
	if b.MaxSingleChargeUnits < 0 {
		errs = append(errs, fmt.Errorf("server config: billing.max_single_charge_units must be >= 0 (got %d)", b.MaxSingleChargeUnits))
	}
	for i, price := range b.DefaultPrices {
		if err := billing.ValidateModelPrice(price); err != nil {
			errs = append(errs, fmt.Errorf("server config: billing.default_prices[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

func (r RateLimitConfig) validate() error {
	var errs []error
	if r.RPM < 0 {
		errs = append(errs, fmt.Errorf("server config: rate_limit.rpm must be >= 0 (got %d)", r.RPM))
	}
	if r.TPM < 0 {
		errs = append(errs, fmt.Errorf("server config: rate_limit.tpm must be >= 0 (got %d)", r.TPM))
	}
	switch r.Backend {
	case "memory", "db":
	default:
		errs = append(errs, fmt.Errorf("server config: unsupported rate_limit.backend %q (expected memory or db)", r.Backend))
	}
	return errors.Join(errs...)
}

func (o ObservabilityConfig) validate(multiNode bool) error {
	var errs []error
	if o.MaxPayloadBytes < 0 {
		errs = append(errs, fmt.Errorf("server config: observability.max_payload_bytes must be >= 0 (got %d)", o.MaxPayloadBytes))
	}
	switch o.Archive.Backend {
	case "fs", "s3":
	default:
		errs = append(errs, fmt.Errorf("server config: unsupported observability.archive.backend %q (expected fs or s3)", o.Archive.Backend))
	}
	if o.Archive.Enabled {
		if multiNode && o.Archive.Backend == "fs" {
			errs = append(errs, errors.New("server config: observability.archive.backend=fs is not permitted in multi-node deployment; use s3"))
		}
		if o.Archive.Backend == "s3" && (o.Archive.S3Endpoint == "" || o.Archive.S3Bucket == "") {
			errs = append(errs, errors.New("server config: observability.archive.s3_endpoint and s3_bucket are required when archive backend is s3"))
		}
	}
	if o.Archive.Interval < 0 {
		errs = append(errs, fmt.Errorf("server config: observability.archive.interval must be >= 0 (got %s)", o.Archive.Interval))
	}
	if o.Archive.RetainHot < 0 {
		errs = append(errs, fmt.Errorf("server config: observability.archive.retain_hot must be >= 0 (got %s)", o.Archive.RetainHot))
	}
	return errors.Join(errs...)
}

func (a AdminConfig) validate() error {
	var errs []error
	if a.SessionTTL < 0 {
		errs = append(errs, fmt.Errorf("server config: admin.session_ttl must be >= 0 (got %s)", a.SessionTTL))
	}
	if a.ReauthMaxAge < 0 {
		errs = append(errs, fmt.Errorf("server config: admin.reauth_max_age must be >= 0 (got %s)", a.ReauthMaxAge))
	}
	if (a.BootstrapUser == "") != (a.BootstrapPass == "") {
		errs = append(errs, errors.New("server config: admin.bootstrap_user and admin.bootstrap_pass must either both be set or both be empty"))
	}
	return errors.Join(errs...)
}

func (c CommerceConfig) validate() error {
	if c.SubscriptionResetInterval < 0 {
		return fmt.Errorf("server config: commerce.subscription_reset_interval must be >= 0 (got %s)", c.SubscriptionResetInterval)
	}
	return nil
}

func (u UpstreamConfig) validate(index int) error {
	var errs []error
	switch protocol.Format(u.Format) {
	case protocol.FormatOpenAIChat,
		protocol.FormatOpenAIResponses,
		protocol.FormatAnthropicMessages,
		protocol.FormatGemini,
		protocol.FormatPassthrough:
	default:
		errs = append(errs, fmt.Errorf("server config: upstreams[%d].format %q is unsupported", index, u.Format))
	}
	if u.BaseURL == "" {
		errs = append(errs, fmt.Errorf("server config: upstreams[%d].base_url must not be empty", index))
	} else {
		parsed, err := url.Parse(u.BaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			errs = append(errs, fmt.Errorf("server config: upstreams[%d].base_url %q must be a valid http or https URL", index, u.BaseURL))
		}
	}
	return errors.Join(errs...)
}
