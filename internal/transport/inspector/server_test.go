package inspector_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/bootstrap/local"
	"github.com/lucasdevco/tokenhub/internal/transport/inspector"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func fetchSession(t *testing.T, baseURL string) string {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/session status %d", resp.StatusCode)
	}
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || payload.Token == "" {
		t.Fatalf("invalid session payload: %+v err=%v", payload, err)
	}
	return payload.Token
}

func TestManagementLifecycleConfigurationAndSecurity(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	directory := t.TempDir()
	filename := filepath.Join(directory, "config.toml")
	original := []byte(strings.Replace(local.DefaultConfig, "port = 5601", "port = "+jsonNumber(port), 1) + "\n[custom_extension]\nkeep = true\n")
	if err := os.WriteFile(filename, original, 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := local.NewManager(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Stop()
	server, err := local.NewInspectorServer(manager, local.InspectorOptions{Address: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go server.Serve()
	session := fetchSession(t, server.URL)

	request := func(method, path string, body any, origin, token string) (int, []byte) {
		t.Helper()
		var content io.Reader
		if body != nil {
			data, _ := json.Marshal(body)
			content = bytes.NewReader(data)
		}
		req, _ := http.NewRequest(method, server.URL+path, content)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.Header.Set("X-Tokenhub-Session", token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return response.StatusCode, data
	}

	for _, credentials := range [][2]string{{"https://evil.example", session}, {server.URL, "wrong"}, {"", session}} {
		code, _ := request("POST", "/api/service/start", map[string]any{}, credentials[0], credentials[1])
		if code != http.StatusForbidden {
			t.Fatalf("unauthorized mutation accepted: %d", code)
		}
	}
	code, _ := request("POST", "/api/service/start", map[string]any{}, server.URL, session)
	if code != http.StatusBadRequest || manager.Status().State != "error" {
		t.Fatal("occupied listener did not produce startup error")
	}
	listener.Close()
	code, data := request("POST", "/api/service/start", map[string]any{}, server.URL, session)
	if code != http.StatusOK || manager.Status().State != "running" {
		t.Fatalf("start: %d %s", code, data)
	}

	for _, path := range []string{"/api/environment", "/api/environment/profiles"} {
		for _, method := range []string{"GET", "POST"} {
			if code, _ := request(method, path, map[string]any{}, server.URL, session); code != http.StatusNotFound {
				t.Fatalf("removed endpoint %s %s returned %d", method, path, code)
			}
		}
	}
	changed := strings.Replace(string(original), `log_dir = "logs"`, `log_dir = "next-logs"`, 1)
	code, data = request("POST", "/api/config", map[string]string{"toml": changed, "version": sha256Hex(original)}, server.URL, session)
	if code != http.StatusOK || !manager.Status().Pending {
		t.Fatalf("save: %d %s", code, data)
	}
	persisted, _ := os.ReadFile(filename)
	if !bytes.Contains(persisted, []byte("[custom_extension]")) {
		t.Fatal("unknown field lost")
	}
	code, _ = request("GET", "/api/files", nil, "", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/files failed: %d", code)
	}
	if dir, err := manager.LogDirectory(); err != nil || dir != filepath.Join(directory, "logs") {
		t.Fatalf("viewer switched directories before restart: %q %v", dir, err)
	}
	code, _ = request("POST", "/api/config", map[string]string{"toml": string(original), "version": sha256Hex(original)}, server.URL, session)
	if code != http.StatusConflict {
		t.Fatal("stale write accepted")
	}
	code, _ = request("POST", "/api/config", map[string]string{"toml": "server = [invalid", "version": sha256Hex(persisted)}, server.URL, session)
	if code != http.StatusBadRequest {
		t.Fatal("invalid TOML accepted")
	}
	after, _ := os.ReadFile(filename)
	if !bytes.Equal(persisted, after) {
		t.Fatal("invalid save replaced configuration")
	}
	code, data = request("POST", "/api/service/restart", map[string]any{}, server.URL, session)
	if code != http.StatusOK || manager.Status().Pending {
		t.Fatalf("restart: %d %s", code, data)
	}
	code, _ = request("POST", "/api/service/stop", map[string]any{}, server.URL, session)
	if code != http.StatusOK || manager.Status().State != "stopped" {
		t.Fatal("stop failed")
	}
	code, _ = request("GET", "/api/files", nil, "", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/files after stop failed: %d", code)
	}
	if dir, err := manager.LogDirectory(); err != nil || dir != filepath.Join(directory, "next-logs") {
		t.Fatalf("viewer did not retain the last active directory after stopping: %q %v", dir, err)
	}
	listener, err = net.Listen("tcp", "127.0.0.1:"+jsonNumber(port))
	if err != nil {
		t.Fatal("stop retained port", err)
	}
	listener.Close()
	code, data = request("GET", "/logs/", nil, "", "")
	if code != http.StatusOK || !bytes.Contains(data, []byte(`id="root"`)) {
		t.Fatalf("logs unavailable with proxy stopped: %d %s", code, data)
	}
	code, _ = request("GET", "/settings/providers", nil, "", "")
	if code != http.StatusOK {
		t.Fatal("SPA route unavailable")
	}
	code, _ = request("GET", "/assets/missing.js", nil, "", "")
	if code != http.StatusNotFound {
		t.Fatal("missing asset fell back to HTML")
	}
	req, _ := http.NewRequest("GET", server.URL+"/api/config", nil)
	req.Host = "evil.example"
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatal("foreign host accepted")
	}
}

func jsonNumber(number int) string { data, _ := json.Marshal(number); return string(data) }

func TestConfigUsesLiteralCredentialsAndRelativePaths(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "config.toml")
	data := local.DefaultConfig + "\n[providers.local]\nbase_url = \"http://127.0.0.1:1234/v1/\"\nactive_account = \"personal\"\n[[providers.local.accounts]]\nid = \"personal\"\nname = \"Personal\"\nkey = \"literal-secret\"\n"
	manager, err := local.NewManager(filename)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Save([]byte(data)); err != nil {
		t.Fatal(err)
	}
	stored, _ := os.ReadFile(filename)
	if !bytes.Contains(stored, []byte("literal-secret")) {
		t.Fatal("literal credential was not persisted")
	}
	cfg, err := local.LoadConfig(filename)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Logging.LogDir != filepath.Join(dir, "logs") {
		t.Fatal("log path not relative to configuration")
	}
}

func TestDirectoryActionsUseManagedPaths(t *testing.T) {
	manager, err := local.NewManager(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var opened []string
	server, err := local.NewInspectorServer(manager, local.InspectorOptions{
		Address:       "127.0.0.1:0",
		OpenDirectory: func(directory string) error { opened = append(opened, directory); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go server.Serve()
	session := fetchSession(t, server.URL)
	for _, kind := range []string{"config", "logs"} {
		req, err := http.NewRequest("POST", server.URL+"/api/directories/"+kind+"/open", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", server.URL)
		req.Header.Set("X-Tokenhub-Session", session)
		req.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", kind, response.StatusCode)
		}
	}
	if len(opened) != 2 || opened[0] != filepath.Dir(manager.Filename) || opened[1] != filepath.Join(filepath.Dir(manager.Filename), "logs") {
		t.Fatalf("unexpected Finder directories: %v", opened)
	}
}

func TestProviderEndpointRequiresSessionAndReturnsUpdatedConfiguration(t *testing.T) {
	manager, err := local.NewManager(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Save([]byte("[server]\n[providers.local]\nbase_url = \"http://127.0.0.1:1234\"\n")); err != nil {
		t.Fatal(err)
	}
	server, err := local.NewInspectorServer(manager, local.InspectorOptions{Address: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go server.Serve()
	session := fetchSession(t, server.URL)
	original, _ := os.ReadFile(manager.Filename)
	for _, authorized := range []bool{false, true} {
		body, _ := json.Marshal(map[string]string{"provider": "local", "version": sha256Hex(original)})
		request, _ := http.NewRequest("POST", server.URL+"/api/provider", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", server.URL)
		if authorized {
			request.Header.Set("X-Tokenhub-Session", session)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if !authorized {
			if response.StatusCode != http.StatusForbidden {
				t.Fatal("unauthenticated switch accepted", response.StatusCode)
			}
			current, _ := os.ReadFile(manager.Filename)
			if !bytes.Equal(current, original) {
				t.Fatal("unauthenticated switch changed config")
			}
			continue
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%d: %s", response.StatusCode, data)
		}
		var result struct{ TOML, Version, Filename string }
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		if result.Version == sha256Hex(original) || result.Filename != manager.Filename || manager.Status().ActiveProvider != "local" {
			t.Fatalf("incomplete switch response: %s", data)
		}
		if _, err := local.ParseConfig([]byte(result.TOML), manager.Filename); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProvidersSessionCRUDAndVersionProtection(t *testing.T) {
	manager, err := local.NewManager(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	server, err := local.NewInspectorServer(manager, local.InspectorOptions{Address: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go server.Serve()
	session := fetchSession(t, server.URL)
	call := func(method string, body any, authorized bool) (int, []byte) {
		t.Helper()
		data, _ := json.Marshal(body)
		request, _ := http.NewRequest(method, server.URL+"/api/providers", bytes.NewReader(data))
		request.Header.Set("Origin", server.URL)
		request.Header.Set("Content-Type", "application/json")
		if authorized {
			request.Header.Set("X-Tokenhub-Session", session)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		result, _ := io.ReadAll(response.Body)
		return response.StatusCode, result
	}
	if status, data := call("GET", nil, false); status != http.StatusForbidden || bytes.Contains(data, []byte("services")) {
		t.Fatal("catalog leaked without session")
	}
	status, data := call("GET", nil, true)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, data)
	}
	var catalog inspector.ProviderCatalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	change := inspector.ProviderChange{Action: "save", New: true, Activate: true, Version: catalog.Version, Service: inspector.ProviderView{ID: "api", Name: "Service", Address: "https://example.com", Header: "Authorization", Template: "Bearer {}", Accounts: []inspector.ProviderAccount{{ID: "personal", Name: "Personal", Key: "private-secret"}}, Active: "personal"}}
	if status, _ := call("POST", change, false); status != http.StatusForbidden {
		t.Fatal("unauthorized mutation accepted")
	}
	status, data = call("POST", change, true)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, data)
	}
	if !bytes.Contains(data, []byte("private-secret")) {
		t.Fatal("saved account not returned")
	}
	if status, _ := call("POST", change, true); status != http.StatusConflict {
		t.Fatalf("stale save status %d", status)
	}
}

func TestSavePreferencesOnlyChangesLoginWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stored     bool
		actual     bool
		requested  bool
		getter     bool
		denied     bool
		wantCalls  int
		wantStatus int
	}{
		{name: "auto start with login disabled", getter: true, denied: true, wantStatus: http.StatusOK},
		{name: "auto start with login enabled", stored: true, actual: true, requested: true, getter: true, denied: true, wantStatus: http.StatusOK},
		{name: "system enabled outside app", actual: true, requested: true, getter: true, denied: true, wantStatus: http.StatusOK},
		{name: "system disabled outside app", stored: true, getter: true, denied: true, wantStatus: http.StatusOK},
		{name: "enable login", requested: true, getter: true, wantCalls: 1, wantStatus: http.StatusOK},
		{name: "disable login", stored: true, actual: true, getter: true, wantCalls: 1, wantStatus: http.StatusOK},
		{name: "login permission denied", requested: true, getter: true, denied: true, wantCalls: 1, wantStatus: http.StatusBadRequest},
		{name: "stored state without getter", stored: true, requested: true, denied: true, wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manager, err := local.NewManager(filepath.Join(dir, "config.toml"))
			if err != nil {
				t.Fatal(err)
			}
			original := inspector.Preferences{OpenAtLogin: tc.stored}
			data, _ := json.Marshal(original)
			if err := os.WriteFile(filepath.Join(dir, "preferences.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			opts := local.InspectorOptions{
				Address: "127.0.0.1:0",
				SetOpenAtLogin: func(enabled bool) error {
					calls++
					if enabled != tc.requested {
						t.Fatalf("unexpected login state: %v", enabled)
					}
					if tc.denied {
						return errors.New("mygo: Operation not permitted")
					}
					return nil
				},
			}
			if tc.getter {
				opts.GetOpenAtLogin = func() bool { return tc.actual }
			}
			server, err := local.NewInspectorServer(manager, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			go server.Serve()
			session := fetchSession(t, server.URL)

			requested := inspector.Preferences{AutoStart: true, OpenAtLogin: tc.requested}
			body, _ := json.Marshal(requested)
			req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/preferences", bytes.NewReader(body))
			req.Header.Set("Origin", server.URL)
			req.Header.Set("X-Tokenhub-Session", session)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			respBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus || calls != tc.wantCalls {
				t.Fatalf("status=%d calls=%d body=%s", resp.StatusCode, calls, respBody)
			}
			want := requested
			if tc.wantStatus != http.StatusOK {
				want = original
			}
			got, err := server.Preferences()
			if err != nil || got != want {
				t.Fatalf("persisted=%+v want=%+v err=%v", got, want, err)
			}
		})
	}
}

func TestPreferenceLocalePersistence(t *testing.T) {
	manager, err := local.NewManager(filepath.Join(t.TempDir(), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	server, err := local.NewInspectorServer(manager, local.InspectorOptions{Address: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go server.Serve()
	session := fetchSession(t, server.URL)

	for _, locale := range []string{"zh-CN", "en", "__unsupported__", ""} {
		body, _ := json.Marshal(inspector.Preferences{AutoStart: true, Locale: locale})
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/preferences", bytes.NewReader(body))
		req.Header.Set("Origin", server.URL)
		req.Header.Set("X-Tokenhub-Session", session)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := http.StatusOK
		if locale == "__unsupported__" {
			want = http.StatusBadRequest
		}
		if resp.StatusCode != want {
			t.Fatalf("locale=%q: status=%d body=%s", locale, resp.StatusCode, respBody)
		}
		prefs, err := server.Preferences()
		if err != nil {
			t.Fatal(err)
		}
		expected := locale
		if locale == "__unsupported__" {
			expected = "en"
		}
		if prefs.Locale != expected || !prefs.AutoStart {
			t.Fatalf("locale=%q preferences=%+v", locale, prefs)
		}
	}
}
