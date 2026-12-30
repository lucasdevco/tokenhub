package local

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/obslog"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStartRejectsOccupiedListener(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg, err := ParseConfig([]byte(fmt.Sprintf("[server]\nhost = \"127.0.0.1\"\nport = %d\n[http_client]\nproxy_from_environment = false\n", occupied.Addr().(*net.TCPAddr).Port)), filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if run, err := Start(context.Background(), cfg); err == nil {
		run.Stop()
		t.Fatal("occupied proxy listener accepted")
	}
}

func TestAtomicSaveRejectsBadPorts(t *testing.T) {
	manager, err := NewManager(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(manager.Filename)
	if err := manager.Save([]byte("[server]\nport = 70000\n")); err == nil {
		t.Fatal("invalid port accepted")
	}
	after, _ := os.ReadFile(manager.Filename)
	if string(after) != string(before) {
		t.Fatal("valid file overwritten")
	}
}

func TestStopClosesUpgradedConnections(t *testing.T) {
	ended := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(ended)
		_, _ = fmt.Fprint(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = io.Copy(io.Discard, conn)
	}))
	defer backend.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	cfg, err := ParseConfig([]byte(fmt.Sprintf("active_provider = \"socket\"\n[server]\nhost = \"127.0.0.1\"\nport = %d\n[http_client]\nproxy_from_environment = false\n[providers.socket]\nbase_url = %q\n", port, backend.URL+"/")), filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Stop()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", address)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 101 {
		t.Fatalf("upgrade: %d", response.StatusCode)
	}
	if err := run.Stop(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("upgraded connection remained open")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("stop did not close upgraded connection")
	}
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("upstream upgraded connection remained open")
	}
	run.mu.Lock()
	remaining := len(run.connections)
	run.mu.Unlock()
	if remaining != 0 {
		t.Fatal("closed connections retained")
	}
}

func TestProxyURLIsConnectable(t *testing.T) {
	for _, example := range []struct{ host, want string }{{"127.0.0.1", "http://127.0.0.1:5601"}, {"0.0.0.0", "http://127.0.0.1:5601"}, {"::", "http://[::1]:5601"}, {"::1", "http://[::1]:5601"}, {"localhost", "http://localhost:5601"}} {
		if got := proxyURL(example.host, 5601); got != example.want {
			t.Fatalf("%s: got %s want %s", example.host, got, example.want)
		}
	}
}

func TestStopDrainsRequestResponseAndProxyOutcome(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer backend.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	dir := t.TempDir()
	config, err := ParseConfig([]byte(fmt.Sprintf("active_provider = \"test\"\n[server]\nhost = \"127.0.0.1\"\nport = %d\n[logging]\nenabled = true\nlog_dir = %q\n[http_client]\nproxy_from_environment = false\n[providers.test]\nbase_url = %q\n", port, dir, backend.URL)), filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Stop()
	response, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/", port), "application/octet-stream", bytes.NewReader(bytes.Repeat([]byte("x"), 2<<20)))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if err := run.Stop(); err != nil {
		t.Fatal(err)
	}
	// No legacy scatter files should be created; logs live in SQLite obs_request_logs + obs_request_payloads.
	scatterFiles, _ := filepath.Glob(filepath.Join(dir, "*_metadata.jsonl"))
	if len(scatterFiles) != 0 {
		t.Fatalf("expected zero legacy scatter files, got %v", scatterFiles)
	}
	rawDB, err := sqlite.OpenRaw(config.DatabasePath)
	if err != nil {
		t.Fatalf("open local obs db: %v", err)
	}
	defer rawDB.Close()
	store, err := obslog.OpenLocalStore(context.Background(), rawDB)
	if err != nil {
		t.Fatalf("OpenLocalStore: %v", err)
	}
	svc, err := obslog.NewService(obslog.Options{Store: store, CapturePayloads: true})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	items, err := svc.List(context.Background(), obslog.ListFilter{Limit: 10})
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 SQLite obs_request_logs record, got len=%d err=%v", len(items), err)
	}
	detail, err := svc.GetDetail(context.Background(), items[0].RequestID)
	if err != nil || detail.Payload == nil || len(detail.Payload.RequestBody) != 2<<20 {
		t.Fatalf("expected 2 MiB request body in SQLite payload (10 MiB default cap), got err=%v payload=%v", err, detail.Payload != nil)
	}
}

func TestStopClosesOwnedObsStoreWithoutProviders(t *testing.T) {
	cfg := &Config{}
	cfg.Logging.Enabled = true
	cfg.Logging.LogDir = t.TempDir()
	cfg.Logging.MaxPayloadBytes = DefaultMaxPayloadBytes
	cfg.DatabasePath = obslog.LocalDBPath(t.TempDir())
	run, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Stop(); err != nil {
		t.Fatal(err)
	}
	if run.ownedObsStore == nil {
		t.Fatal("expected Start without shared store to open ownedObsStore")
	}
}

func TestLocalStructuredAIRelayAndCoreDBSeparation(t *testing.T) {
	var seenAuth string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-local\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-local\",\"choices\":[],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":2,\"total_tokens\":8}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backend.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	tomlSrc := fmt.Sprintf("active_provider = \"openai\"\n[server]\nhost = \"127.0.0.1\"\nport = %d\n[logging]\nenabled = true\nlog_dir = %q\n[http_client]\nproxy_from_environment = false\n[providers.openai]\nbase_url = %q\n[providers.openai.authorization]\nbackend_key = \"sk-synthetic-local-key\"\n", port, filepath.Join(dir, "logs"), backend.URL)
	cfg, err := ParseConfig([]byte(tomlSrc), cfgPath)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	run, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer run.Stop()

	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port), "application/json",
		bytes.NewReader([]byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
	}
	if !bytes.Contains(body, []byte("hello")) {
		t.Fatalf("missing streamed content: %s", string(body))
	}
	if seenAuth != "Bearer sk-synthetic-local-key" {
		t.Fatalf("expected backend auth header, got %q", seenAuth)
	}

	// Verify config.toml is the single config source: router snapshot is loaded in memory
	// and tokenhub.db remains strictly the capture index DB (zero Core DB / routing tables).
	if run.gateway.router.Version() == 0 {
		t.Fatal("expected local routing snapshot to be loaded")
	}
	rawDB, err := sqlite.OpenRaw(cfg.DatabasePath)
	if err != nil {
		t.Fatalf("open capture index db: %v", err)
	}
	defer rawDB.Close()
	var tableCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('routing_channels', 'schema_migrations', 'billing_wallets')`).Scan(&tableCount); err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	if tableCount != 0 {
		t.Fatalf("local capture index db must not contain Core DB tables, got %d", tableCount)
	}
}

func TestAppRunAndGracefulShutdown(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	app, err := NewApp(AppOptions{
		ConfigPath:    cfgPath,
		ListenAddress: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()

	// Poll inspector /api/status until serving.
	var ok bool
	for range 30 {
		resp, err := http.Get(app.URL() + "/api/status")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ok = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !ok {
		cancel()
		<-done
		t.Fatal("inspector /api/status did not become ready")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("App.Run returned error on clean shutdown: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "app.log")); err != nil {
		t.Fatalf("expected app.log to be created: %v", err)
	}
}
