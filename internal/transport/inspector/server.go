// Package inspector exposes read-only observability log inspection APIs and
// the loopback local proxy management server.
package inspector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/i18n"
	"github.com/lucasdevco/tokenhub/internal/obslog"
)

var ErrProviderConflict = errors.New("provider configuration was modified; reload and try again")

type Status struct {
	State          string `json:"state"`
	Error          string `json:"error,omitempty"`
	Pending        bool   `json:"pending"`
	Address        string `json:"address"`
	ConfigFile     string `json:"config_file"`
	ActiveProvider string `json:"active_provider"`
}

// ProviderAccount is a named upstream credential.
type ProviderAccount struct {
	ID   string `toml:"id" json:"id"`
	Name string `toml:"name" json:"name"`
	Key  string `toml:"key" json:"key"`
}

type ProviderView struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Address      string            `json:"address"`
	Kind         string            `json:"kind"`
	Accounts     []ProviderAccount `json:"accounts"`
	Active       string            `json:"active"`
	Header       string            `json:"header"`
	Template     string            `json:"template"`
	Logging      bool              `json:"logging"`
	ProxyEnabled bool              `json:"proxy_enabled"`
}

type ProviderCatalog struct {
	Services []ProviderView `json:"services"`
	Active   string         `json:"active"`
	Version  string         `json:"version"`
	Status   Status         `json:"status"`
}

type ProviderChange struct {
	Action   string       `json:"action"`
	Service  ProviderView `json:"service"`
	Provider string       `json:"provider"`
	Account  string       `json:"account"`
	Version  string       `json:"version"`
	New      bool         `json:"new"`
	Activate bool         `json:"activate"`
}

// LocalController is the narrow consumer interface implemented by bootstrap/local
// for managing the dynamically startable local proxy port and TOML configuration.
type LocalController interface {
	ConfigPath() string
	DatabasePath() string
	LogDirectory() (string, error)
	ObsLog() (*obslog.Service, error)
	LiveHub() *obslog.LiveHub
	Status() Status
	Start() error
	Stop() error
	Restart() error
	Validate(data []byte) error
	Save(data []byte) error
	SelectProvider(name, expectedVersion string) error
	ReadProviders() (ProviderCatalog, error)
	ChangeProvider(change ProviderChange) (ProviderCatalog, error)
}

type Preferences struct {
	Locale      string `json:"locale,omitempty"`
	AutoStart   bool   `json:"auto_start"`
	OpenAtLogin bool   `json:"open_at_login"`
}

type Options struct {
	Address        string
	UIHandler      http.Handler
	SetOpenAtLogin func(bool) error
	GetOpenAtLogin func() bool
	OpenDirectory  func(string) error
}

type Server struct {
	Controller LocalController
	URL        string
	listener   net.Listener
	http       *http.Server
	session    string
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	logs       http.Handler
	options    Options
}

func New(controller LocalController, options Options) (*Server, error) {
	if controller == nil {
		return nil, errors.New("inspector: controller must not be nil")
	}
	if options.Address == "" {
		options.Address = "127.0.0.1:5602"
	}
	if options.UIHandler == nil {
		options.UIHandler = http.NotFoundHandler()
	}
	host, _, err := net.SplitHostPort(options.Address)
	if err != nil {
		return nil, err
	}
	if host != "127.0.0.1" && host != "::1" {
		return nil, fmt.Errorf("management server must listen on loopback")
	}
	listener, err := net.Listen("tcp", options.Address)
	if err != nil {
		return nil, fmt.Errorf("management listener (another tokenhub may already be running): %w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		listener.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		Controller: controller,
		listener:   listener,
		URL:        "http://" + listener.Addr().String(),
		session:    hex.EncodeToString(random),
		ctx:        ctx,
		cancel:     cancel,
		options:    options,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		send(w, map[string]string{"token": s.session})
	})
	mux.HandleFunc("GET /api/capabilities", func(w http.ResponseWriter, r *http.Request) {
		send(w, map[string]bool{"settings": true, "finder": s.options.OpenDirectory != nil})
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		send(w, controller.Status())
	})
	mux.HandleFunc("GET /api/config", s.config)
	mux.HandleFunc("POST /api/config/validate", s.validate)
	mux.HandleFunc("POST /api/config", s.save)
	mux.HandleFunc("POST /api/provider", s.selectProvider)
	mux.HandleFunc("GET /api/providers", s.providers)
	mux.HandleFunc("POST /api/providers", s.providers)
	mux.HandleFunc("POST /api/service/{action}", s.control)
	mux.HandleFunc("GET /api/preferences", s.getPreferences)
	mux.HandleFunc("POST /api/preferences", s.savePreferences)
	mux.HandleFunc("POST /api/directories/{kind}/open", s.openDirectory)
	mux.HandleFunc("GET /api/", s.viewLogs)
	mux.HandleFunc("/api/", http.NotFound)
	mux.Handle("GET /logs/", options.UIHandler)
	mux.Handle("/", options.UIHandler)
	s.http = &http.Server{Handler: s.secure(mux), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	return s, nil
}

func (s *Server) Serve() error {
	err := s.http.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Close() error {
	s.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := s.http.Shutdown(ctx)
	_ = s.http.Close()
	return err
}

func (s *Server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != s.listener.Addr().String() {
			http.Error(w, "Invalid management host", http.StatusForbidden)
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" && origin != s.URL {
			http.Error(w, "Cross-origin request denied", http.StatusForbidden)
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
			http.Error(w, "Cross-site request denied", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if origin != s.URL || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Tokenhub-Session")), []byte(s.session)) != 1 {
				http.Error(w, "Invalid management session", http.StatusForbidden)
				return
			}
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func send(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	send(w, map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		fail(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

func version(data []byte) string { hash := sha256.Sum256(data); return hex.EncodeToString(hash[:]) }

func (s *Server) config(w http.ResponseWriter, r *http.Request) {
	filename := s.Controller.ConfigPath()
	data, err := os.ReadFile(filename)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	send(w, map[string]string{"toml": string(data), "version": version(data), "filename": filename})
}

type configInput struct {
	TOML    string `json:"toml"`
	Version string `json:"version"`
}

func (s *Server) validate(w http.ResponseWriter, r *http.Request) {
	var input configInput
	if !decode(w, r, &input) {
		return
	}
	if err := s.Controller.Validate([]byte(input.TOML)); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	send(w, map[string]bool{"valid": true})
}

func (s *Server) save(w http.ResponseWriter, r *http.Request) {
	var input configInput
	if !decode(w, r, &input) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.Controller.ConfigPath())
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if version(data) != input.Version {
		fail(w, http.StatusConflict, fmt.Errorf("configuration was modified; reload before saving"))
		return
	}
	if err := s.Controller.Save([]byte(input.TOML)); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	send(w, map[string]string{"version": version([]byte(input.TOML))})
}

func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	var err error
	switch r.PathValue("action") {
	case "start":
		err = s.Controller.Start()
	case "stop":
		err = s.Controller.Stop()
	case "restart":
		err = s.Controller.Restart()
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	send(w, s.Controller.Status())
}

func (s *Server) preferencesFile() string {
	return filepath.Join(filepath.Dir(s.Controller.ConfigPath()), "preferences.json")
}

func (s *Server) Preferences() (Preferences, error) {
	var prefs Preferences
	data, err := os.ReadFile(s.preferencesFile())
	if errors.Is(err, os.ErrNotExist) {
		return prefs, nil
	}
	if err != nil {
		return prefs, err
	}
	err = json.Unmarshal(data, &prefs)
	return prefs, err
}

func (s *Server) getPreferences(w http.ResponseWriter, r *http.Request) {
	prefs, err := s.Preferences()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if s.options.GetOpenAtLogin != nil {
		prefs.OpenAtLogin = s.options.GetOpenAtLogin()
	}
	send(w, map[string]any{"preferences": prefs, "login_supported": s.options.SetOpenAtLogin != nil})
}

func (s *Server) savePreferences(w http.ResponseWriter, r *http.Request) {
	var prefs Preferences
	if !decode(w, r, &prefs) {
		return
	}
	if prefs.Locale != "" && !i18n.Supported(prefs.Locale) {
		fail(w, http.StatusBadRequest, fmt.Errorf("unsupported locale: %s", prefs.Locale))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, err := s.Preferences()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if s.options.SetOpenAtLogin == nil && prefs.OpenAtLogin {
		fail(w, http.StatusBadRequest, fmt.Errorf("open at login requires the macOS desktop app"))
		return
	}
	if s.options.GetOpenAtLogin != nil {
		old.OpenAtLogin = s.options.GetOpenAtLogin()
	}
	loginChanged := s.options.SetOpenAtLogin != nil && prefs.OpenAtLogin != old.OpenAtLogin
	if loginChanged {
		if err := s.options.SetOpenAtLogin(prefs.OpenAtLogin); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
	}
	data, _ := json.MarshalIndent(prefs, "", "  ")
	if err := atomicWriteFile(s.preferencesFile(), data); err != nil {
		if loginChanged {
			_ = s.options.SetOpenAtLogin(old.OpenAtLogin)
		}
		fail(w, http.StatusInternalServerError, err)
		return
	}
	send(w, prefs)
}

func (s *Server) viewLogs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	handler := s.logs
	if handler == nil {
		svc, err := s.Controller.ObsLog()
		if err != nil {
			s.mu.Unlock()
			fail(w, http.StatusInternalServerError, err)
			return
		}
		handler = NewLogHandler(svc, s.Controller.LiveHub(), s.options.UIHandler)
		s.logs = handler
	}
	s.mu.Unlock()
	handler.ServeHTTP(w, r)
}

// openDirectory accepts a fixed directory kind, never a caller-supplied path.
func (s *Server) openDirectory(w http.ResponseWriter, r *http.Request) {
	if s.options.OpenDirectory == nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("open in Finder requires the macOS desktop app"))
		return
	}
	var directory string
	switch r.PathValue("kind") {
	case "config":
		directory = filepath.Dir(s.Controller.ConfigPath())
	case "logs":
		var err error
		directory, err = s.Controller.LogDirectory()
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err := s.options.OpenDirectory(directory); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	send(w, map[string]bool{"opened": true})
}

func (s *Server) selectProvider(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Provider string `json:"provider"`
		Version  string `json:"version"`
	}
	if !decode(w, r, &input) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Controller.SelectProvider(input.Provider, input.Version); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	s.config(w, r)
}

func (s *Server) providers(w http.ResponseWriter, r *http.Request) {
	// This endpoint includes credentials, including on reads.
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Tokenhub-Session")), []byte(s.session)) != 1 {
		fail(w, http.StatusForbidden, fmt.Errorf("Invalid management session"))
		return
	}
	var result ProviderCatalog
	var err error
	if r.Method == http.MethodPost {
		var input ProviderChange
		if !decode(w, r, &input) {
			return
		}
		s.mu.Lock()
		result, err = s.Controller.ChangeProvider(input)
		s.mu.Unlock()
	} else {
		result, err = s.Controller.ReadProviders()
	}
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrProviderConflict) {
			status = http.StatusConflict
		}
		fail(w, status, err)
		return
	}
	send(w, result)
}

func atomicWriteFile(filename string, data []byte) error {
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
