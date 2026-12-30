package local

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/lucasdevco/tokenhub/internal/obslog"
	"golang.org/x/net/http/httpguts"
)

// Provider defines an upstream service. Incoming protocol paths are preserved.
type Provider struct {
	Name          string               `toml:"name,omitempty"`
	Kind          string               `toml:"kind,omitempty"`
	Accounts      []ProviderAccount    `toml:"accounts,omitempty"`
	ActiveAccount string               `toml:"active_account,omitempty"`
	BaseURL       string               `toml:"base_url"`
	Logging       *bool                `toml:"logging"`
	ProxyEnabled  *bool                `toml:"proxy_enabled,omitempty"`
	Authorization *AuthorizationConfig `toml:"authorization"`
}

// AuthorizationConfig injects a backend credential and optionally requires a
// different credential from clients of the local proxy.
type AuthorizationConfig struct {
	Header     string `toml:"header"`
	BackendKey string `toml:"backend_key"`
	Template   string `toml:"template"`
	ClientKey  string `toml:"client_key"`
}

type HTTPClientConfig struct {
	ProxyURL             string `toml:"proxy_url"`
	ProxyFromEnvironment *bool  `toml:"proxy_from_environment"`
}

type ServerConfig struct {
	Port int    `toml:"port"`
	Host string `toml:"host"`
}

const (
	DefaultLogRetentionDays = 7
	DefaultMaxPayloadBytes  = obslog.DefaultLocalMaxPayloadBytes // 10 MiB
	DefaultArchiveRetainHot = 24 * time.Hour
	DefaultArchiveInterval  = 5 * time.Minute
)

// DefaultDataDirName defaults to ".tokenhub-dev" for local development.
// Production builds override it via:
//
//	-ldflags "-X github.com/lucasdevco/tokenhub/internal/bootstrap/local.DefaultDataDirName=.tokenhub"
var DefaultDataDirName = ".tokenhub-dev"

// DefaultDataDir returns the default configuration and data directory for local mode.
func DefaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return DefaultDataDirName
	}
	return filepath.Join(home, DefaultDataDirName)
}

// DefaultConfigPath returns the default TOML config path for local mode.
func DefaultConfigPath() string {
	return filepath.Join(DefaultDataDir(), "config.toml")
}

// ResolveDefaultConfigPath prefers ./config.toml in the current working
// directory if it exists as a regular file, falling back to DefaultConfigPath.
func ResolveDefaultConfigPath() string {
	if info, err := os.Stat("config.toml"); err == nil && !info.IsDir() {
		if abs, err := filepath.Abs("config.toml"); err == nil {
			return abs
		}
		return "config.toml"
	}
	return DefaultConfigPath()
}

type LocalArchiveConfig struct {
	Enabled   bool   `toml:"enabled"`
	Dir       string `toml:"dir,omitempty"`
	RetainHot string `toml:"retain_hot,omitempty"`
	Interval  string `toml:"interval,omitempty"`
}

func (a LocalArchiveConfig) retainHotDuration() (time.Duration, error) {
	if strings.TrimSpace(a.RetainHot) == "" {
		return DefaultArchiveRetainHot, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(a.RetainHot))
	if err != nil || d < 0 {
		return 0, fmt.Errorf("logging.archive.retain_hot %q must be a non-negative duration", a.RetainHot)
	}
	return d, nil
}

func (a LocalArchiveConfig) intervalDuration() (time.Duration, error) {
	if strings.TrimSpace(a.Interval) == "" {
		return DefaultArchiveInterval, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(a.Interval))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("logging.archive.interval %q must be a positive duration", a.Interval)
	}
	return d, nil
}

type Config struct {
	DatabasePath string        `toml:"-"`
	WebUI        *WebUIConfig  `toml:"webui"`
	Server       *ServerConfig `toml:"server"`
	Logging      struct {
		Enabled         bool               `toml:"enabled"`
		Console         bool               `toml:"console"`
		LogDir          string             `toml:"log_dir"`
		RetentionDays   *int               `toml:"retention_days,omitempty"`
		MaxPayloadBytes int                `toml:"max_payload_bytes,omitempty"`
		LiveTail        *bool              `toml:"live_tail,omitempty"`
		Archive         LocalArchiveConfig `toml:"archive"`
	} `toml:"logging"`
	HTTPClient     HTTPClientConfig    `toml:"http_client"`
	Providers      map[string]Provider `toml:"providers"`
	ActiveProvider string              `toml:"active_provider"`
}

func (c *Config) liveTailEnabled() bool {
	return c.Logging.LiveTail == nil || *c.Logging.LiveTail
}

type WebUIConfig struct {
	Host string `toml:"host"`
	Port int    `toml:"port"`
}

func renderAuthorizationValue(template, key string) string {
	return strings.Replace(template, "{}", key, 1)
}

func validateProviderAuthorization(providerName string, authorization *AuthorizationConfig) error {
	if authorization == nil {
		return nil
	}

	authorization.Header = strings.TrimSpace(authorization.Header)
	if authorization.Header == "" {
		authorization.Header = "Authorization"
	}
	if !httpguts.ValidHeaderFieldName(authorization.Header) {
		return fmt.Errorf("provider %s authorization header %q is invalid", providerName, authorization.Header)
	}
	if authorization.Template == "" {
		if strings.EqualFold(authorization.Header, "Authorization") {
			authorization.Template = "Bearer {}"
		} else {
			return fmt.Errorf("provider %s authorization template is required for header %q", providerName, authorization.Header)
		}
	}
	if strings.Count(authorization.Template, "{}") != 1 {
		return fmt.Errorf("provider %s authorization template must contain exactly one {} placeholder", providerName)
	}

	if authorization.BackendKey == "" && authorization.ClientKey == "" {
		return fmt.Errorf("provider %s authorization requires backend_key, client_key, or both", providerName)
	}

	for _, key := range []string{authorization.BackendKey, authorization.ClientKey} {
		if strings.HasPrefix(key, "${") && strings.HasSuffix(key, "}") {
			return fmt.Errorf("provider %s: 不再支持环境变量引用，请直接填写密钥", providerName)
		}
	}
	if authorization.BackendKey != "" {
		if !httpguts.ValidHeaderFieldValue(renderAuthorizationValue(authorization.Template, authorization.BackendKey)) {
			return fmt.Errorf("provider %s authorization backend value is not a valid HTTP header value", providerName)
		}
	}

	if authorization.ClientKey != "" {
		if !httpguts.ValidHeaderFieldValue(renderAuthorizationValue(authorization.Template, authorization.ClientKey)) {
			return fmt.Errorf("provider %s authorization client value is not a valid HTTP header value", providerName)
		}
	}
	return nil
}

func loadConfig(filename string) (*Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	return ParseConfig(data, filename)
}

// ParseConfig validates configuration without reading external credential sources or writing files.
func ParseConfig(data []byte, filename string) (*Config, error) {
	config, err := decodeLocalConfig(data)
	if err != nil {
		return nil, err
	}
	base, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return nil, err
	}
	config.normalize(base)
	if err := config.validate(); err != nil {
		return nil, err
	}
	return config, nil
}

// LoadConfig reads and validates a configuration file.
func LoadConfig(filename string) (*Config, error) { return loadConfig(filename) }

func decodeLocalConfig(data []byte) (*Config, error) {
	var config Config
	// Unknown top-level custom sections (e.g. user extensions edited via WebUI)
	// are intentionally allowed; only explicitly removed legacy sections are rejected.
	md, err := toml.Decode(string(data), &config)
	if err != nil {
		return nil, err
	}
	if err := rejectRemovedSections(md); err != nil {
		return nil, err
	}
	return &config, nil
}

func rejectRemovedSections(md toml.MetaData) error {
	var errs []error
	if md.IsDefined("proxy") {
		errs = append(errs, errors.New("proxy section is no longer supported; remove it and use server with providers"))
	}
	if md.IsDefined("routes") {
		errs = append(errs, errors.New("routes is no longer supported; use providers with base_url and active_provider; remove provider prefixes from client URLs"))
	}
	if md.IsDefined("server", "not_found") {
		errs = append(errs, errors.New("server.not_found is no longer supported; requests without an active provider return 503"))
	}
	return errors.Join(errs...)
}

func (c *Config) normalize(baseDir string) {
	if c.Server != nil {
		if c.Server.Host == "" {
			c.Server.Host = "localhost"
		}
		if c.Server.Port == 0 {
			c.Server.Port = 5601
		}
	}
	if c.Logging.RetentionDays == nil {
		days := DefaultLogRetentionDays
		c.Logging.RetentionDays = &days
	}
	if c.Logging.MaxPayloadBytes == 0 {
		c.Logging.MaxPayloadBytes = DefaultMaxPayloadBytes
	}
	if c.Logging.LiveTail == nil {
		enabled := true
		c.Logging.LiveTail = &enabled
	}
	c.DatabasePath = obslog.LocalDBPath(baseDir)
	if c.Logging.LogDir == "" {
		c.Logging.LogDir = "logs"
	}
	if !filepath.IsAbs(c.Logging.LogDir) {
		c.Logging.LogDir = filepath.Join(baseDir, c.Logging.LogDir)
	}
	c.Logging.Archive.Dir = strings.TrimSpace(c.Logging.Archive.Dir)
	if c.Logging.Archive.Dir == "" {
		c.Logging.Archive.Dir = filepath.Join(baseDir, "archives")
	} else if !filepath.IsAbs(c.Logging.Archive.Dir) {
		c.Logging.Archive.Dir = filepath.Join(baseDir, c.Logging.Archive.Dir)
	}
}

func (c *Config) validate() error {
	var errs []error

	serverErr := c.validateServer()
	errs = append(errs,
		serverErr,
		c.validateWebUI(),
		c.validateLogging(),
		c.validateProviders(),
	)
	if serverErr == nil {
		errs = append(errs, c.validateRuntimeWiring())
	}

	return errors.Join(errs...)
}

func (c *Config) validateServer() error {
	if c.Server == nil {
		return errors.New("configuration must include a server section")
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return errors.New("server.port must be between 1 and 65535")
	}
	return nil
}

func (c *Config) validateWebUI() error {
	if c.WebUI == nil {
		return nil
	}
	host, port := c.WebUI.Host, c.WebUI.Port
	ip := net.ParseIP(host)
	if (host != "" && host != "localhost" && (ip == nil || !ip.IsLoopback())) || port < 0 || port > 65535 {
		return errors.New("webui requires a loopback host and a port between 1 and 65535")
	}
	return nil
}

func (c *Config) validateLogging() error {
	var errs []error
	if c.Logging.RetentionDays != nil && *c.Logging.RetentionDays < 0 {
		errs = append(errs, errors.New("logging.retention_days must be 0 or greater"))
	}
	if c.Logging.MaxPayloadBytes < 0 {
		errs = append(errs, errors.New("logging.max_payload_bytes must be 0 or greater"))
	}
	if _, err := c.Logging.Archive.retainHotDuration(); err != nil {
		errs = append(errs, err)
	}
	if _, err := c.Logging.Archive.intervalDuration(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *Config) validateProviders() error {
	if len(c.Providers) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Providers))
	for name := range c.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []error
	for _, providerName := range names {
		provider := c.Providers[providerName]
		if err := validateProvider(providerName, &provider); err != nil {
			errs = append(errs, err)
			continue
		}
		c.Providers[providerName] = provider
	}
	return errors.Join(errs...)
}

func validateProvider(providerName string, provider *Provider) error {
	if len(provider.Accounts) > 0 {
		ids, names := map[string]bool{}, map[string]bool{}
		selected := false
		common := provider.Authorization
		for _, account := range provider.Accounts {
			if strings.TrimSpace(account.ID) == "" || strings.TrimSpace(account.Name) == "" || ids[account.ID] || names[account.Name] || strings.TrimSpace(account.Key) == "" {
				return fmt.Errorf("provider %s: 账号需要唯一编号、名称和非空密钥", providerName)
			}
			ids[account.ID], names[account.Name] = true, true
			auth := AuthorizationConfig{}
			if common != nil {
				auth = *common
			}
			auth.BackendKey = account.Key
			if err := validateProviderAuthorization(providerName, &auth); err != nil {
				return err
			}
			if account.ID == provider.ActiveAccount {
				provider.Authorization = &auth
				selected = true
			}
		}
		if !selected {
			return fmt.Errorf("provider %s: 请选择有效的账号", providerName)
		}
		return nil
	}
	if provider.ActiveAccount != "" {
		return fmt.Errorf("provider %s: 当前账号不存在", providerName)
	}
	return validateProviderAuthorization(providerName, provider.Authorization)
}

func (c *Config) validateRuntimeWiring() error {
	client := buildHTTPClientProxyConfig(c)
	endpoints, _, err := describeHTTPClientProxyConfig(client)
	if err != nil {
		return err
	}
	var errs []error
	if err := validateHTTPClientProxyEndpoints(endpoints, configuredListenerAddresses(c)); err != nil {
		errs = append(errs, err)
	}
	if err := validateLocalProviders(c); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
