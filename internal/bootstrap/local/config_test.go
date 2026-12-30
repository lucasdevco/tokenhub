package local

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/obslog"
)

func TestDatabasePathUsesConfigDirectory(t *testing.T) {
	root := t.TempDir()
	filename := filepath.Join(root, "config.toml")
	for _, logDir := range []string{"logs", filepath.Join(t.TempDir(), "external-logs")} {
		config, err := ParseConfig([]byte("[server]\nport = 5601\n[logging]\nlog_dir = '"+logDir+"'\n[http_client]\nproxy_from_environment = false\n"), filename)
		if err != nil {
			t.Fatal(err)
		}
		if config.DatabasePath != obslog.LocalDBPath(root) {
			t.Fatalf("database follows logs instead of config: %s", config.DatabasePath)
		}
	}
	manager, err := NewManager(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if manager.DatabasePath() != obslog.LocalDBPath(root) {
		t.Fatal("manager and obslog use different database paths")
	}
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	return path
}

func TestWebUIConfiguration(t *testing.T) {
	for _, host := range []string{"", "127.0.0.1", "localhost", "::1", "0.0.0.0", "::", "external.test"} {
		t.Run(host, func(t *testing.T) {
			filename := writeTestConfig(t, "[server]\nport = 5601\n[webui]\nhost = '"+host+"'\nport = 5602\n")
			config, err := loadConfig(filename)
			if host == "0.0.0.0" || host == "::" || host == "external.test" {
				if err == nil {
					t.Fatal("nonloopback web UI accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if config.WebUI == nil || config.WebUI.Port != 5602 {
				t.Fatal("web UI config missing")
			}
		})
	}
}

func TestWebUIPortValidation(t *testing.T) {
	for _, port := range []string{"-1", "0", "1", "65535", "65536"} {
		t.Run(port, func(t *testing.T) {
			_, err := ParseConfig([]byte("[server]\n[webui]\nport = "+port+"\n"), filepath.Join(t.TempDir(), "config.toml"))
			invalid := port == "-1" || port == "65536"
			if (err != nil) != invalid {
				t.Fatalf("port %s: %v", port, err)
			}
		})
	}
}

func TestLoadConfigAppliesServerDefaultsWhenServerPresent(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
[server]
[logging]
enabled = false
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if config.Server == nil {
		t.Fatal("expected server config")
	}
	if config.Server.Host != "localhost" || config.Server.Port != 5601 {
		t.Fatalf("unexpected default server address %s:%d", config.Server.Host, config.Server.Port)
	}
}

func TestLoadConfigAppliesProviderAuthorizationDefaults(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
[server]
[providers.api]
base_url = "https://example.com/"
[providers.api.authorization]
backend_key = "literal-secret"
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	authorization := config.Providers["api"].Authorization
	if authorization == nil {
		t.Fatal("expected provider authorization")
	}
	if authorization.Header != "Authorization" || authorization.Template != "Bearer {}" {
		t.Fatalf("unexpected authorization defaults: %#v", authorization)
	}
	if got := renderAuthorizationValue(authorization.Template, authorization.BackendKey); got != "Bearer literal-secret" {
		t.Fatalf("rendered backend value = %q", got)
	}
}

func TestLoadConfigAllowsClientOnlyAuthorization(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
[server]
[providers.api]
base_url = "https://example.com/"
[providers.api.authorization]
client_key = "local-secret"
template = "Bearer {}"
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	authorization := config.Providers["api"].Authorization
	if authorization == nil || authorization.BackendKey != "" || authorization.ClientKey != "local-secret" {
		t.Fatalf("unexpected client-only authorization: %#v", authorization)
	}
}

func TestLoadConfigRequiresTemplateForCustomAuthorizationHeader(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
[server]
[providers.api]
base_url = "https://example.com/"
[providers.api.authorization]
header = "X-API-Key"
backend_key = "backend-secret"
`))
	if err == nil {
		t.Fatal("expected a custom authorization header without a template to fail")
	}
	if !strings.Contains(err.Error(), `template is required for header "X-API-Key"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsEmptyAuthorization(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
[server]
[providers.api]
base_url = "https://example.com/"
[providers.api.authorization]
`))
	if err == nil {
		t.Fatal("expected empty authorization to fail")
	}
	if !strings.Contains(err.Error(), "backend_key, client_key, or both") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestConfigIgnoresEnvironmentFilesAndRejectsCredentialReferences(t *testing.T) {
	t.Setenv("TOKENHUB_TEST_KEY", "process-secret")
	path := writeTestConfig(t, "[server]\n[providers.api]\nbase_url = 'https://example.com'\nactive_account = 'personal'\naccounts = [{id = 'personal', name = 'Personal', key = 'literal-secret'}]\n")
	// Malformed env files are never opened, even when present beside the config.
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), ".env"), []byte("TOKENHUB_TEST_KEY=\"unterminated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), ".env-profiles.json"), []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Providers["api"].Authorization.BackendKey != "literal-secret" {
		t.Fatal("credential did not come from configuration")
	}
	for _, fields := range []string{
		"[providers.api.authorization]\nbackend_key = '${TOKENHUB_TEST_KEY}'",
		"[providers.api.authorization]\nclient_key = '${TOKENHUB_TEST_KEY}'",
		"active_account = 'personal'\naccounts = [{id = 'personal', name = 'Personal', key = '${TOKENHUB_TEST_KEY}'}]",
	} {
		_, err := ParseConfig([]byte("[server]\n[providers.api]\nbase_url = 'https://example.com'\n"+fields+"\n"), path)
		if err == nil || !strings.Contains(err.Error(), "不再支持环境变量引用") {
			t.Fatalf("environment reference accepted: %v", err)
		}
	}
}

func TestLoadConfigValidatesAuthorizationTemplate(t *testing.T) {
	for _, template := range []string{"Bearer key", "{} {}"} {
		_, err := loadConfig(writeTestConfig(t, `
[server]
[providers.api]
base_url = "https://example.com/"
[providers.api.authorization]
backend_key = "backend-secret"
template = "`+template+`"
`))
		if err == nil {
			t.Fatalf("expected template %q to fail", template)
		}
		if !strings.Contains(err.Error(), "exactly one {}") {
			t.Fatalf("unexpected error for template %q: %v", template, err)
		}
	}
}

func TestLoadConfigRejectsProvidersWithoutServer(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
[logging]
enabled = false
[providers.api]
base_url = "https://example.com/"
`))
	if err == nil {
		t.Fatal("expected providers without server to fail")
	}
	if !strings.Contains(err.Error(), "configuration must include a server section") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsConfigWithoutListeners(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
[logging]
enabled = false
`))
	if err == nil {
		t.Fatal("expected config without server to fail")
	}
	if !strings.Contains(err.Error(), "include a server section") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsRemovedProxySection(t *testing.T) {
	for _, content := range []string{"[proxy]\n", "[server]\n[proxy]\n"} {
		_, err := loadConfig(writeTestConfig(t, content))
		if err == nil || !strings.Contains(err.Error(), "proxy section is no longer supported") {
			t.Fatalf("expected removed proxy section error, got %v", err)
		}
	}
}

func TestProviderConfigurationRejectsLegacyAndInvalidSelection(t *testing.T) {
	for _, source := range []string{
		"[server]\n[routes]\n",
		"[server]\nnot_found = '/404/'\n",
		"active_provider = 'missing'\n[server]\n[providers]\n",
		"[server]\n[providers.test]\nbase_url = 'relative'\n",
	} {
		if _, err := ParseConfig([]byte(source), filepath.Join(t.TempDir(), "config.toml")); err == nil {
			t.Fatalf("invalid config accepted: %s", source)
		}
	}
}

func TestLoggingRetentionDaysConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	cfg, err := ParseConfig([]byte("[server]\n[logging]\nenabled = true\n"), path)
	if err != nil {
		t.Fatalf("default retention failed: %v", err)
	}
	if cfg.Logging.RetentionDays == nil || *cfg.Logging.RetentionDays != DefaultLogRetentionDays {
		t.Fatalf("default retention = %v, want %d", cfg.Logging.RetentionDays, DefaultLogRetentionDays)
	}

	cfg, err = ParseConfig([]byte("[server]\n[logging]\nenabled = true\nretention_days = 0\n"), path)
	if err != nil {
		t.Fatalf("zero retention failed: %v", err)
	}
	if cfg.Logging.RetentionDays == nil || *cfg.Logging.RetentionDays != 0 {
		t.Fatalf("zero retention = %v, want 0", cfg.Logging.RetentionDays)
	}

	cfg, err = ParseConfig([]byte("[server]\n[logging]\nenabled = true\nretention_days = 14\n"), path)
	if err != nil {
		t.Fatalf("custom retention failed: %v", err)
	}
	if cfg.Logging.RetentionDays == nil || *cfg.Logging.RetentionDays != 14 {
		t.Fatalf("custom retention = %v, want 14", cfg.Logging.RetentionDays)
	}

	if _, err := ParseConfig([]byte("[server]\n[logging]\nenabled = true\nretention_days = -1\n"), path); err == nil {
		t.Fatal("negative retention_days accepted")
	}

	// Verify B1 defaults: 10 MiB max_payload_bytes, live_tail = true, archive disabled by default.
	cfg, err = ParseConfig([]byte("[server]\n[logging]\nenabled = true\n"), path)
	if err != nil {
		t.Fatalf("defaults parse failed: %v", err)
	}
	if cfg.Logging.MaxPayloadBytes != 10<<20 {
		t.Fatalf("default max_payload_bytes = %d, want %d", cfg.Logging.MaxPayloadBytes, 10<<20)
	}
	if !cfg.liveTailEnabled() {
		t.Fatal("expected live_tail enabled by default")
	}
	if cfg.Logging.Archive.Enabled {
		t.Fatal("expected archive disabled by default (SQLite-only)")
	}
	if _, err := ParseConfig([]byte("[server]\n[logging]\nmax_payload_bytes = -1\n"), path); err == nil {
		t.Fatal("negative max_payload_bytes accepted")
	}
	if _, err := ParseConfig([]byte("[server]\n[logging.archive]\nenabled = true\nretain_hot = \"bad\"\n"), path); err == nil {
		t.Fatal("invalid archive retain_hot accepted")
	}
}

func TestExampleConfigParses(t *testing.T) {
	examplePath := filepath.Join("..", "..", "..", "configs", "local.example.toml")
	cfg, err := LoadConfig(examplePath)
	if err != nil {
		t.Fatalf("LoadConfig(%s) failed: %v", examplePath, err)
	}
	if cfg.ActiveProvider != "openai" {
		t.Fatalf("active_provider = %q, want openai", cfg.ActiveProvider)
	}
	if _, ok := cfg.Providers["openai"]; !ok {
		t.Fatal("expected openai provider in local.example.toml")
	}
	if _, ok := cfg.Providers["anthropic"]; !ok {
		t.Fatal("expected anthropic provider in local.example.toml")
	}
}

func TestParseConfigAggregatesErrorsAndPreservesCustomSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	// Unknown top-level custom sections remain allowed (used by inspector UI preservation).
	if _, err := ParseConfig([]byte("[server]\n[custom_extension]\nkeep = true\n"), path); err != nil {
		t.Fatalf("expected custom top-level section to be allowed, got %v", err)
	}

	// Independent section errors are aggregated in a single validation pass.
	bad := `
[server]
host = "127.0.0.1"
port = 5601

[webui]
host = "0.0.0.0"
port = 5602

[logging]
retention_days = -2

[providers.api]
base_url = "https://example.com"
[providers.api.authorization]
`
	_, err := ParseConfig([]byte(bad), path)
	if err == nil {
		t.Fatal("expected aggregated validation errors")
	}
	for _, want := range []string{
		"webui requires a loopback host",
		"logging.retention_days must be 0 or greater",
		"backend_key, client_key, or both",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("aggregated error missing %q:\n%v", want, err)
		}
	}
}

func TestDefaultConfigPathUsesDevDirByDefault(t *testing.T) {
	orig := DefaultDataDirName
	t.Cleanup(func() { DefaultDataDirName = orig })

	if got := filepath.ToSlash(DefaultConfigPath()); !strings.HasSuffix(got, "/.tokenhub-dev/config.toml") && got != ".tokenhub-dev/config.toml" {
		t.Fatalf("DefaultConfigPath() = %q, want suffix .tokenhub-dev/config.toml", got)
	}

	workDir := t.TempDir()
	t.Chdir(workDir)
	if got := ResolveDefaultConfigPath(); got != DefaultConfigPath() {
		t.Fatalf("ResolveDefaultConfigPath() without cwd file = %q, want %q", got, DefaultConfigPath())
	}

	cwdConfig := filepath.Join(workDir, "config.toml")
	if err := os.WriteFile(cwdConfig, []byte("[server]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wantAbs, _ := filepath.EvalSymlinks(cwdConfig)
	gotAbs, _ := filepath.EvalSymlinks(ResolveDefaultConfigPath())
	if gotAbs != wantAbs {
		t.Fatalf("ResolveDefaultConfigPath() with cwd file = %q, want %q", gotAbs, wantAbs)
	}

	DefaultDataDirName = ".tokenhub"
	if got := filepath.ToSlash(DefaultConfigPath()); !strings.HasSuffix(got, "/.tokenhub/config.toml") && got != ".tokenhub/config.toml" {
		t.Fatalf("overridden DefaultConfigPath() = %q, want suffix .tokenhub/config.toml", got)
	}
}
