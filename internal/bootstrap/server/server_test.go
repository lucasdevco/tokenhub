package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/routing"
	"github.com/lucasdevco/tokenhub/internal/worker"
)

func TestConfigGuardsAndEnvOverrides(t *testing.T) {
	t.Setenv("TOKENHUB_DB_DRIVER", "sqlite")
	t.Setenv("TOKENHUB_DB_DSN", filepath.Join(t.TempDir(), "core.db"))
	t.Setenv("TOKENHUB_MULTI_NODE", "true")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected sqlite + multi_node to be rejected")
	}

	t.Setenv("TOKENHUB_DB_DRIVER", "postgres")
	t.Setenv("TOKENHUB_DB_DSN", "postgres://user:pass@127.0.0.1:5432/tokenhub")
	t.Setenv("TOKENHUB_OBS_ARCHIVE_ENABLED", "true")
	t.Setenv("TOKENHUB_OBS_ARCHIVE_BACKEND", "fs")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected fs archive backend in multi_node mode to be rejected")
	}

	t.Setenv("TOKENHUB_OBS_ARCHIVE_ENABLED", "false")
	t.Setenv("TOKENHUB_OBS_ARCHIVE_BACKEND", "")
	t.Setenv("TOKENHUB_LISTEN", "127.0.0.1:9090")
	t.Setenv("TOKENHUB_INSTANCE_ID", "srv-test-1")
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("expected valid postgres multi-node config, got %v", err)
	}
	if cfg.Listen != "127.0.0.1:9090" || cfg.InstanceID != "srv-test-1" || !cfg.MultiNode {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestExampleConfigParses(t *testing.T) {
	examplePath := filepath.Join("..", "..", "..", "configs", "server.example.toml")
	cfg, err := LoadConfig(examplePath)
	if err != nil {
		t.Fatalf("LoadConfig(%s) failed: %v", examplePath, err)
	}
	if cfg.Database.Driver != "sqlite" {
		t.Fatalf("database.driver = %q, want sqlite", cfg.Database.Driver)
	}
	if len(cfg.Upstreams) < 2 {
		t.Fatalf("expected at least 2 upstreams in server.example.toml, got %d", len(cfg.Upstreams))
	}
	if len(cfg.Billing.DefaultPrices) < 2 {
		t.Fatalf("expected default_prices to unmarshal from server.example.toml, got %+v", cfg.Billing.DefaultPrices)
	}
	for _, price := range cfg.Billing.DefaultPrices {
		if err := billing.ValidateModelPrice(price); err != nil {
			t.Fatalf("invalid default_prices entry %+v: %v", price, err)
		}
		if price.InputPerMillionUSD == "" || price.OutputPerMillionUSD == "" {
			t.Fatalf("expected non-empty rates in default_prices entry: %+v", price)
		}
	}
}

func TestConfigStrictDecodeAndAggregatedValidation(t *testing.T) {
	// Unknown TOML fields (including removed [capture]) are rejected via md.Undecoded().
	if _, err := ParseConfig([]byte("multinode = true\n")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
	if _, err := ParseConfig([]byte("[capture]\ndir = \"logs\"\n")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected removed [capture] section to be rejected as unknown field, got %v", err)
	}

	// Empty or comment-only TOML falls back to valid defaults.
	cfg, err := ParseConfig([]byte("# comment only\n"))
	if err != nil {
		t.Fatalf("empty TOML should succeed with defaults, got %v", err)
	}
	if cfg.Listen != "127.0.0.1:8080" || cfg.Database.Driver != "sqlite" || cfg.LogFormat != "text" || cfg.LogColor != "auto" {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	// Multiple validation errors are aggregated in one pass via errors.Join.
	badTOML := `
listen = "not-a-host-port"
shutdown_grace = "-5s"
log_format = "xml"
log_color = "rainbow"

[database]
driver = "sqlite"
dsn = "test.db"
max_open_conns = -1

[gateway]
proxy_url = "ftp://proxy.local:1234"

[[billing.default_prices]]
model = "gpt-4o"
input_per_million_usd = "-1.0"
output_per_million_usd = "2.0"

[rate_limit]
backend = "invalid"

[admin]
bootstrap_user = "only-user"

[[upstreams]]
id = "dup"
format = "unknown_proto"
base_url = "ftp://bad.example.com"

[[upstreams]]
id = "dup"
format = "openai_chat"
base_url = "https://api.openai.com"
`
	_, err = ParseConfig([]byte(badTOML))
	if err == nil {
		t.Fatal("expected aggregated validation errors")
	}
	for _, want := range []string{
		"invalid listen address",
		"shutdown_grace must be positive",
		"unsupported log_format",
		"unsupported log_color",
		"database.max_open_conns",
		"gateway.proxy_url",
		"billing.default_prices[0]",
		"rate_limit.backend",
		"bootstrap_user and admin.bootstrap_pass",
		`upstreams[0].format "unknown_proto"`,
		"upstreams[0].base_url",
		`upstreams[1].id "dup" is duplicated`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("aggregated error missing %q:\n%v", want, err)
		}
	}

	// Multiple malformed env overrides are also aggregated.
	t.Setenv("TOKENHUB_MULTI_NODE", "not-a-bool")
	t.Setenv("TOKENHUB_DB_MAX_OPEN_CONNS", "not-an-int")
	t.Setenv("TOKENHUB_SHUTDOWN_GRACE", "not-a-duration")
	_, err = LoadConfig("")
	if err == nil {
		t.Fatal("expected aggregated env parse errors")
	}
	for _, want := range []string{"TOKENHUB_MULTI_NODE", "TOKENHUB_DB_MAX_OPEN_CONNS", "TOKENHUB_SHUTDOWN_GRACE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("env error missing %q:\n%v", want, err)
		}
	}
}

func TestServerLifecycleHealthzReadyzHeartbeatAndUI(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.InstanceID = "srv-lifecycle-1"
	cfg.ShutdownGrace = 3 * time.Second
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(root, "core.db")

	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := app.Listen()
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + addr

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()

	deadline := time.Now().Add(3 * time.Second)
	for !app.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("server did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// /healthz
	resp, err := http.Get(baseURL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz failed: resp=%v err=%v", resp, err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if health["instance_id"] != "srv-lifecycle-1" {
		t.Fatalf("unexpected healthz payload: %+v", health)
	}

	// /readyz
	resp, err = http.Get(baseURL + "/readyz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/readyz failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// /api/capabilities reports server edition without legacy local capture routes.
	resp, err = http.Get(baseURL + "/api/capabilities")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/capabilities failed: resp=%v err=%v", resp, err)
	}
	var caps map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&caps)
	resp.Body.Close()
	if caps["edition"] != "server" || caps["admin"] != true {
		t.Fatalf("unexpected /api/capabilities payload: %+v", caps)
	}

	// /api/requests is no longer mounted on server (observability uses /api/admin/logs).
	resp, err = http.Get(baseURL + "/api/requests")
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/api/requests expected 404, got resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// / serves embedded serverdist SPA
	resp, err = http.Get(baseURL + "/")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/ failed: resp=%v err=%v", resp, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `id="root"`) {
		t.Fatalf("expected serverdist SPA HTML, got %q", string(body))
	}

	// Verify instance_heartbeats row was written as running.
	var status string
	if err := app.CoreDB().DB().QueryRow("SELECT status FROM instance_heartbeats WHERE instance_id = ?", "srv-lifecycle-1").Scan(&status); err != nil {
		t.Fatalf("heartbeat query failed: %v", err)
	}
	if status != "running" {
		t.Fatalf("expected heartbeat status 'running', got %q", status)
	}

	// Trigger graceful shutdown.
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("server Run returned error: %v", err)
	}
	if app.Ready() {
		t.Fatal("expected ready=false after shutdown")
	}
}

func TestServerGatewayCrossProtocolStreamingEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer upstream-secret" {
			http.Error(w, "bad upstream request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello from server\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(root, "core.db")
	cfg.Gateway.APIKey = "client-token-123"
	cfg.Upstreams = []UpstreamConfig{{
		ID:           "oai-1",
		Name:         "OpenAI",
		Format:       "openai_chat",
		BaseURL:      upstream.URL,
		APIKey:       "upstream-secret",
		Models:       []string{"claude-sonnet-4"},
		ModelMapping: map[string]string{"claude-sonnet-4": "gpt-4o"},
	}}

	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := app.Listen()
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()
	defer func() { cancel(); <-done }()

	for !app.Ready() {
		time.Sleep(10 * time.Millisecond)
	}

	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", "client-token-123")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "hello from server") || !strings.Contains(string(body), "event: message_stop") {
		t.Fatalf("unexpected gateway response: status=%d body=%s", resp.StatusCode, body)
	}

	// Verify live hot-reload: insert a new channel into Core DB and publish TopicRouting.
	if err := app.RoutingRepo().SaveChannel(context.Background(), routing.Channel{
		ID: "oai-hot", Name: "HotChannel", Format: protocol.FormatOpenAIChat,
		BaseURL: upstream.URL, GroupID: "default", Enabled: true, Models: []string{"hot-model"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.RoutingRepo().SaveChannelKey(context.Background(), routing.ChannelKey{
		ID: "oai-hot-k1", ChannelID: "oai-hot", APIKey: "upstream-secret", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	app.Bus().Publish(context.Background(), worker.TopicRouting, 2)
	if _, err := app.Router().Precheck(context.Background(), routing.PrecheckQuery{Model: "hot-model"}); err != nil {
		t.Fatalf("hot-reloaded model not routable: %v", err)
	}
}

func TestServerBillingQuotaAndRateLimitEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer upstream.Close()

	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(root, "core.db")
	cfg.Billing.Enabled = true
	cfg.Billing.DefaultPrices = []billing.ModelPrice{{
		Model:               "gpt-4o",
		InputPerMillionUSD:  "1.00",
		OutputPerMillionUSD: "2.00",
	}}
	cfg.RateLimit.RPM = 2
	cfg.Upstreams = []UpstreamConfig{{
		ID:      "oai-1",
		Name:    "OpenAI",
		Format:  "openai_chat",
		BaseURL: upstream.URL,
		APIKey:  "sk-up",
		Models:  []string{"gpt-4o"},
	}}

	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := app.Listen()
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	for !app.Ready() {
		time.Sleep(10 * time.Millisecond)
	}

	callChat := func() *http.Response {
		resp, err := http.Post("http://"+addr+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-4o","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. No balance yet -> 402 Payment Required.
	resp := callChat()
	resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected 402 without funds, got %d", resp.StatusCode)
	}

	// 2. Credit wallet -> 200 OK and exact charge (10*1000 + 5*2000 = 20,000 units) settled.
	if err := app.Billing().CreditWallet(context.Background(), "default", 500_000, "topup-1", "topup"); err != nil {
		t.Fatal(err)
	}
	resp = callChat()
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after funding wallet, got %d", resp.StatusCode)
	}
	w, err := app.Billing().GetWallet(context.Background(), "default")
	if err != nil || w.BalanceUnits != 480_000 || w.ReservedUnits != 0 {
		t.Fatalf("unexpected wallet after settle: %+v err=%v", w, err)
	}

	// 3. Third request within 1 minute hits RPM=2 -> 429 Too Many Requests!
	resp = callChat()
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 3rd request (RPM=2), got %d", resp.StatusCode)
	}
}

func TestServerAdminControlPlaneTokensAuditMetricsEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-s5","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.Database.DSN = filepath.Join(dir, "server-stage5.db")
	cfg.Admin = AdminConfig{
		JWTSecret:     "synthetic-e2e-jwt-secret-32-bytes!!",
		BootstrapUser: "superadmin",
		BootstrapPass: "synthetic-super-pass",
	}
	cfg.Commerce = CommerceConfig{
		WebhookSecrets: map[string]string{"stripe": "whsec_synthetic_e2e"},
	}
	cfg.Upstreams = []UpstreamConfig{{
		ID:      "u1",
		Name:    "mock-openai",
		Format:  "openai_chat",
		BaseURL: upstream.URL,
		APIKey:  "sk-synthetic-up",
		Models:  []string{"gpt-4o"},
	}}

	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	addr, err := app.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	for !app.Ready() {
		time.Sleep(10 * time.Millisecond)
	}
	base := "http://" + addr

	// 1. Login as bootstrap superadmin.
	loginResp, err := http.Post(base+"/api/auth/login", "application/json", strings.NewReader(`{"username":"superadmin","password":"synthetic-super-pass"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: resp=%v err=%v", loginResp, err)
	}
	var loginBody struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginBody)
	loginResp.Body.Close()
	if loginBody.Token == "" {
		t.Fatal("expected non-empty session JWT")
	}

	// 2. Create a DB API token via /api/admin/tokens with W3C traceparent propagation.
	req, _ := http.NewRequest(http.MethodPost, base+"/api/admin/tokens", strings.NewReader(`{"tenant_id":"t-e2e","name":"e2e-key"}`))
	req.Header.Set("Authorization", "Bearer "+loginBody.Token)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	tokResp, err := http.DefaultClient.Do(req)
	if err != nil || tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("create token failed: resp=%v err=%v", tokResp, err)
	}
	var tokBody struct {
		Plaintext string `json:"plaintext"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tokBody)
	tokResp.Body.Close()
	if !strings.HasPrefix(tokBody.Plaintext, "th_live_") {
		t.Fatalf("unexpected api token plaintext: %q", tokBody.Plaintext)
	}

	// 3. Call /v1/chat/completions with the DB API token (valid -> 200; invalid th_ token -> 401).
	gwReq, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	gwReq.Header.Set("Authorization", "Bearer "+tokBody.Plaintext)
	gwResp, err := http.DefaultClient.Do(gwReq)
	if err != nil || gwResp.StatusCode != http.StatusOK {
		t.Fatalf("gateway with db token failed: resp=%v err=%v", gwResp, err)
	}
	_, _ = io.ReadAll(gwResp.Body)
	gwResp.Body.Close()

	badReq, _ := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	badReq.Header.Set("Authorization", "Bearer th_live_invalid_token_xyz")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid th_ token, got resp=%v err=%v", badResp, err)
	}
	badResp.Body.Close()

	// 4. Verify /api/admin/audit has redacted token creation entry (no plaintext!).
	audReq, _ := http.NewRequest(http.MethodGet, base+"/api/admin/audit?action=api_token.create", nil)
	audReq.Header.Set("Authorization", "Bearer "+loginBody.Token)
	audResp, err := http.DefaultClient.Do(audReq)
	if err != nil || audResp.StatusCode != http.StatusOK {
		t.Fatalf("audit query failed: resp=%v err=%v", audResp, err)
	}
	audBytes, _ := io.ReadAll(audResp.Body)
	audResp.Body.Close()
	if !strings.Contains(string(audBytes), "api_token.create") ||
		!strings.Contains(string(audBytes), "4bf92f3577b34da6a3ce929d0e0e4736") ||
		strings.Contains(string(audBytes), tokBody.Plaintext) {
		t.Fatalf("unexpected audit response: %s", string(audBytes))
	}

	// 5. Verify /metrics exposes Prometheus counters with real model label.
	mResp, err := http.Get(base + "/metrics")
	if err != nil || mResp.StatusCode != http.StatusOK {
		t.Fatalf("metrics failed: resp=%v err=%v", mResp, err)
	}
	mBytes, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if !strings.Contains(string(mBytes), `tokenhub_gateway_requests_total{protocol="openai_chat",model="gpt-4o",status_class="2xx"} 1`) {
		t.Fatalf("missing gateway request counter in /metrics:\n%s", string(mBytes))
	}
}

func TestZeroConfigDevDataDirAndPersistedJWTSecret(t *testing.T) {
	origDir := DefaultDataDirName
	t.Cleanup(func() { DefaultDataDirName = origDir })

	def := DefaultConfig()
	if got := filepath.ToSlash(def.Database.DSN); !strings.HasSuffix(got, "/.tokenhub-dev/tokenhub-server.db") && got != ".tokenhub-dev/tokenhub-server.db" {
		t.Fatalf("DefaultConfig().Database.DSN = %q, want suffix .tokenhub-dev/tokenhub-server.db", got)
	}

	// Single-node SQLite zero-config startup persists .jwt_secret so sessions survive restarts.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nested", "tokenhub-server.db")
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.Database.DSN = dbPath

	app1, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("first New failed: %v", err)
	}
	addr1, err := app1.Listen()
	if err != nil {
		t.Fatalf("first Listen failed: %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- app1.Run(ctx1) }()
	for !app1.Ready() {
		time.Sleep(10 * time.Millisecond)
	}

	// Create initial admin via /api/auth/setup.
	setupResp, err := http.Post("http://"+addr1+"/api/auth/setup", "application/json", strings.NewReader(`{"username":"zero","password":"synthetic-zero-pass"}`))
	if err != nil || setupResp.StatusCode != http.StatusCreated {
		t.Fatalf("setup failed: resp=%v err=%v", setupResp, err)
	}
	var st struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(setupResp.Body).Decode(&st)
	setupResp.Body.Close()
	if st.Token == "" {
		t.Fatal("expected non-empty token from /api/auth/setup")
	}

	cancel1()
	<-done1

	// Restart server pointing at the same DB without setting jwt_secret: token must still be valid.
	app2, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second New failed: %v", err)
	}
	addr2, err := app2.Listen()
	if err != nil {
		t.Fatalf("second Listen failed: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- app2.Run(ctx2) }()
	for !app2.Ready() {
		time.Sleep(10 * time.Millisecond)
	}

	meReq, _ := http.NewRequest(http.MethodGet, "http://"+addr2+"/api/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+st.Token)
	meResp, err := http.DefaultClient.Do(meReq)
	if err != nil || meResp.StatusCode != http.StatusOK {
		t.Fatalf("persisted session failed after restart: resp=%v err=%v", meResp, err)
	}
	meResp.Body.Close()

	cancel2()
	<-done2
}

func TestResolveDefaultConfigPathPrecedence(t *testing.T) {
	origDir := DefaultDataDirName
	t.Cleanup(func() { DefaultDataDirName = origDir })

	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(workDir)

	// 1. Neither CWD nor ~/.tokenhub-dev/server.toml exists -> "".
	if got := ResolveDefaultConfigPath(); got != "" {
		t.Fatalf("expected empty path when no config exists, got %q", got)
	}

	// 2. Fallback to ~/.tokenhub-dev/server.toml when present.
	homeCfg := filepath.Join(home, ".tokenhub-dev", "server.toml")
	if err := os.MkdirAll(filepath.Dir(homeCfg), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeCfg, []byte("listen = \"127.0.0.1:8080\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveDefaultConfigPath(); got != homeCfg {
		t.Fatalf("expected home fallback %q, got %q", homeCfg, got)
	}

	// 3. CWD ./server.toml takes precedence over ~/.tokenhub-dev/server.toml.
	cwdCfg := filepath.Join(workDir, "server.toml")
	if err := os.WriteFile(cwdCfg, []byte("listen = \"127.0.0.1:9090\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wantAbs, _ := filepath.EvalSymlinks(cwdCfg)
	gotAbs, _ := filepath.EvalSymlinks(ResolveDefaultConfigPath())
	if gotAbs != wantAbs {
		t.Fatalf("expected cwd config %q to win, got %q", wantAbs, gotAbs)
	}
}

func TestServerBannerTextAndJSONSuppression(t *testing.T) {
	for _, tc := range []struct {
		format     string
		wantBanner bool
	}{
		{format: "text", wantBanner: true},
		{format: "json", wantBanner: false},
	} {
		t.Run(tc.format, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Listen = "127.0.0.1:0"
			cfg.LogFormat = tc.format
			cfg.Database.DSN = filepath.Join(t.TempDir(), "banner.db")

			app, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var buf bytes.Buffer
			app.SetBannerOutput(&buf)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- app.Run(ctx) }()
			for !app.Ready() {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run: %v", err)
			}

			got := buf.String()
			if tc.wantBanner {
				if !strings.Contains(got, "TokenHub · Server Gateway") || !strings.Contains(got, "Admin UI") {
					t.Fatalf("expected server banner in text mode, got:\n%s", got)
				}
			} else if got != "" {
				t.Fatalf("expected banner suppressed in json mode, got:\n%s", got)
			}
		})
	}
}

func TestServerObsLogRecordArchiveAndReadBackEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-obs","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"archived-answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.Database.DSN = filepath.Join(dir, "server-obs.db")
	cfg.Admin = AdminConfig{
		JWTSecret:     "synthetic-obs-jwt-secret-32-bytes!!",
		BootstrapUser: "admin",
		BootstrapPass: "synthetic-obs-pass",
	}
	// Single-node default archive backend is "fs" (local disk implementing S3 ObjectStore).
	cfg.Observability.Archive.Enabled = true
	cfg.Upstreams = []UpstreamConfig{{
		ID:      "u1",
		Name:    "mock-openai",
		Format:  "openai_chat",
		BaseURL: upstream.URL,
		APIKey:  "sk-synthetic-up",
		Models:  []string{"gpt-4o"},
	}}

	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	addr, err := app.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	for !app.Ready() {
		time.Sleep(10 * time.Millisecond)
	}
	base := "http://" + addr

	// 1. Login as admin.
	loginResp, err := http.Post(base+"/api/auth/login", "application/json", strings.NewReader(`{"username":"admin","password":"synthetic-obs-pass"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: resp=%v err=%v", loginResp, err)
	}
	var loginBody struct{ Token string `json:"token"` }
	_ = json.NewDecoder(loginResp.Body).Decode(&loginBody)
	loginResp.Body.Close()

	// 2. Send a gateway inference request.
	gwResp, err := http.Post(base+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello-obs"}]}`))
	if err != nil || gwResp.StatusCode != http.StatusOK {
		t.Fatalf("gateway request failed: resp=%v err=%v", gwResp, err)
	}
	_, _ = io.ReadAll(gwResp.Body)
	gwResp.Body.Close()

	// 3. List metadata via GET /api/admin/logs -> payload_state == "db".
	listReq, _ := http.NewRequest(http.MethodGet, base+"/api/admin/logs", nil)
	listReq.Header.Set("Authorization", "Bearer "+loginBody.Token)
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil || listResp.StatusCode != http.StatusOK {
		t.Fatalf("list obs logs failed: resp=%v err=%v", listResp, err)
	}
	var listBody struct {
		Logs []struct {
			RequestID    string `json:"request_id"`
			Model        string `json:"model"`
			PayloadState string `json:"payload_state"`
		} `json:"logs"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listBody)
	listResp.Body.Close()
	if len(listBody.Logs) != 1 || listBody.Logs[0].PayloadState != "db" || listBody.Logs[0].Model != "gpt-4o" {
		t.Fatalf("unexpected obs log list: %+v", listBody.Logs)
	}
	reqID := listBody.Logs[0].RequestID

	// 4. Trigger archive via POST /api/admin/logs/archive -> writes to local FS archive & clears payload table!
	archReq, _ := http.NewRequest(http.MethodPost, base+"/api/admin/logs/archive", strings.NewReader(`{"batch_size":50}`))
	archReq.Header.Set("Authorization", "Bearer "+loginBody.Token)
	archResp, err := http.DefaultClient.Do(archReq)
	if err != nil || archResp.StatusCode != http.StatusOK {
		t.Fatalf("archive obs logs failed: resp=%v err=%v", archResp, err)
	}
	var archBody struct {
		Archived          int   `json:"archived"`
		RemainingPayloads int64 `json:"remaining_payloads"`
	}
	_ = json.NewDecoder(archResp.Body).Decode(&archBody)
	archResp.Body.Close()
	if archBody.Archived != 1 || archBody.RemainingPayloads != 0 {
		t.Fatalf("unexpected archive report: %+v", archBody)
	}

	// 5. Read detail via GET /api/admin/logs/{id} -> transparently fetched from archive!
	detReq, _ := http.NewRequest(http.MethodGet, base+"/api/admin/logs/"+reqID, nil)
	detReq.Header.Set("Authorization", "Bearer "+loginBody.Token)
	detResp, err := http.DefaultClient.Do(detReq)
	if err != nil || detResp.StatusCode != http.StatusOK {
		t.Fatalf("get obs detail failed: resp=%v err=%v", detResp, err)
	}
	detBytes, _ := io.ReadAll(detResp.Body)
	detResp.Body.Close()
	if !strings.Contains(string(detBytes), `"payload_source":"archive"`) || !strings.Contains(string(detBytes), "archived-answer") {
		t.Fatalf("expected archived payload readback, got: %s", string(detBytes))
	}
}
