package local

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/lucasdevco/tokenhub/internal/obslog"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/provider"
	"github.com/lucasdevco/tokenhub/internal/routing"
	"github.com/lucasdevco/tokenhub/internal/transport/gateway"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
	"golang.org/x/net/http/httpguts"
)

type localProviderAuth struct {
	Header       string
	BackendValue string
	ClientValue  string
}

type localProviderEntry struct {
	id           string
	name         string
	baseURL      string
	parsedURL    *url.URL
	auth         *localProviderAuth
	proxyEnabled *bool
	logEnabled   bool
}

// localGateway wires config.toml providers into the shared routing.Router,
// provider.Client, relay.UseCase, and transport/gateway.LocalHandler.
type localGateway struct {
	mu         sync.RWMutex
	router     *routing.Router
	client     *provider.Client
	relayRec   *relay.UseCase
	relayNoRec *relay.UseCase
	observer   *localObsAdapter
	handler    *gateway.LocalHandler
	providers  map[string]*localProviderEntry
}

func newLocalGateway(ctx context.Context, cfg *Config, obsSvc *obslog.Service, liveHub *obslog.LiveHub, logger *slog.Logger, proxyCfg provider.HTTPClientProxyConfig) (*localGateway, error) {
	router := routing.NewRouter(nil, routing.RouterOptions{})
	client, err := provider.NewClient(provider.ClientOptions{
		HTTPClientProxy:       &proxyCfg,
		PassThroughClientAuth: true,
	})
	if err != nil {
		return nil, err
	}
	adapter := localRoutingAdapter{router: router}
	relayRec, err := relay.New(adapter, client, relay.NoopBiller{}, logger)
	if err != nil {
		return nil, err
	}
	relayNoRec, err := relay.New(adapter, client, relay.NoopBiller{}, logger)
	if err != nil {
		return nil, err
	}
	var obsAdapter *localObsAdapter
	if obsSvc != nil {
		maxBytes := cfg.Logging.MaxPayloadBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxPayloadBytes
		}
		obsAdapter = &localObsAdapter{
			svc:      obsSvc,
			live:     liveHub,
			maxBytes: maxBytes,
			logger:   logger,
		}
		relayRec.SetObserver(obsAdapter, maxBytes)
		if liveHub != nil {
			relayRec.SetLiveObserver(obsAdapter)
		}
	}
	gw := &localGateway{
		router:     router,
		client:     client,
		relayRec:   relayRec,
		relayNoRec: relayNoRec,
		observer:   obsAdapter,
		handler:    gateway.NewLocalHandler(),
		providers:  make(map[string]*localProviderEntry),
	}
	if err := gw.ReplaceProviders(ctx, cfg, obsSvc, liveHub); err != nil {
		_ = gw.Close(context.Background())
		return nil, err
	}
	return gw, nil
}

func (g *localGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.handler.ServeHTTP(w, r)
}

func validateLocalProviders(cfg *Config) error {
	for name, p := range cfg.Providers {
		if _, err := parseLocalProviderURL(name, p.BaseURL); err != nil {
			return err
		}
		if _, err := buildLocalProviderAuth(p.Authorization); err != nil {
			return err
		}
	}
	if cfg.ActiveProvider != "" {
		if _, ok := cfg.Providers[cfg.ActiveProvider]; !ok {
			return fmt.Errorf("provider %q does not exist", cfg.ActiveProvider)
		}
	}
	return nil
}

func parseLocalProviderURL(name, baseURL string) (*url.URL, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("provider name must not be empty")
	}
	target, err := url.Parse(baseURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" || target.User != nil || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return nil, fmt.Errorf("provider %q base_url must be an HTTP(S) URL without credentials, query or fragment", name)
	}
	return target, nil
}

func buildLocalProviderAuth(a *AuthorizationConfig) (*localProviderAuth, error) {
	if a == nil {
		return nil, nil
	}
	out := &localProviderAuth{Header: strings.TrimSpace(a.Header)}
	if out.Header == "" {
		out.Header = "Authorization"
	}
	if !httpguts.ValidHeaderFieldName(out.Header) {
		return nil, fmt.Errorf("invalid authorization header name %q", out.Header)
	}
	if a.BackendKey != "" {
		out.BackendValue = renderAuthorizationValue(a.Template, a.BackendKey)
	}
	if a.ClientKey != "" {
		out.ClientValue = renderAuthorizationValue(a.Template, a.ClientKey)
	}
	if out.BackendValue == "" && out.ClientValue == "" {
		return nil, fmt.Errorf("authorization requires a backend value, a client value, or both")
	}
	if out.BackendValue != "" && !httpguts.ValidHeaderFieldValue(out.BackendValue) {
		return nil, fmt.Errorf("authorization backend value is not a valid HTTP header value")
	}
	if out.ClientValue != "" && !httpguts.ValidHeaderFieldValue(out.ClientValue) {
		return nil, fmt.Errorf("authorization client value is not a valid HTTP header value")
	}
	return out, nil
}

// ReplaceProviders updates the in-memory routing snapshot and swaps the active
// gateway target atomically without restarting the listener.
func (g *localGateway) ReplaceProviders(_ context.Context, cfg *Config, obsSvc *obslog.Service, liveHub *obslog.LiveHub) error {
	if err := validateLocalProviders(cfg); err != nil {
		return err
	}
	nextEntries := make(map[string]*localProviderEntry, len(cfg.Providers))
	for id, p := range cfg.Providers {
		parsedURL, err := parseLocalProviderURL(id, p.BaseURL)
		if err != nil {
			return err
		}
		auth, err := buildLocalProviderAuth(p.Authorization)
		if err != nil {
			return err
		}
		enabled := cfg.Logging.Enabled
		if p.Logging != nil {
			enabled = *p.Logging
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = id
		}
		nextEntries[id] = &localProviderEntry{
			id:           id,
			name:         name,
			baseURL:      p.BaseURL,
			parsedURL:    parsedURL,
			auth:         auth,
			proxyEnabled: p.ProxyEnabled,
			logEnabled:   enabled,
		}
	}

	g.mu.Lock()
	if obsSvc != nil && g.observer == nil {
		maxBytes := cfg.Logging.MaxPayloadBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxPayloadBytes
		}
		g.observer = &localObsAdapter{
			svc:      obsSvc,
			live:     liveHub,
			maxBytes: maxBytes,
		}
		g.relayRec.SetObserver(g.observer, maxBytes)
		if liveHub != nil {
			g.relayRec.SetLiveObserver(g.observer)
		}
	}
	g.providers = nextEntries
	g.loadRouterSnapshot(nextEntries, cfg.ActiveProvider)
	g.handler.SetTarget(g.buildGatewayTargetLocked(nextEntries[cfg.ActiveProvider]))
	g.mu.Unlock()
	return nil
}

// SelectProvider switches the active provider in the lock-free memory snapshot.
func (g *localGateway) SelectProvider(_ context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if name != "" {
		if _, ok := g.providers[name]; !ok {
			return fmt.Errorf("provider %q does not exist", name)
		}
	}
	g.loadRouterSnapshot(g.providers, name)
	g.handler.SetTarget(g.buildGatewayTargetLocked(g.providers[name]))
	return nil
}

func (g *localGateway) buildGatewayTargetLocked(entry *localProviderEntry) *gateway.LocalTarget {
	if entry == nil {
		return nil
	}
	uc := g.relayNoRec
	var obs gateway.LocalObserver
	if entry.logEnabled && g.observer != nil {
		uc = g.relayRec
		obs = g.observer
	}
	target := &gateway.LocalTarget{
		ProviderID:   entry.id,
		ProviderName: entry.name,
		BaseURL:      entry.parsedURL,
		Relay:        uc,
		Transport:    g.client.Transport(entry.proxyEnabled),
		Observer:     obs,
	}
	if entry.auth != nil {
		target.HasAuthConfig = true
		target.AuthHeader = entry.auth.Header
		target.BackendAuthValue = entry.auth.BackendValue
		target.ClientAuthValue = entry.auth.ClientValue
	}
	return target
}

func (g *localGateway) loadRouterSnapshot(entries map[string]*localProviderEntry, activeID string) {
	groups := []routing.Group{
		{ID: "default", Name: "default", Multiplier: 1.0, Enabled: true},
	}
	channels := make([]routing.Channel, 0, len(entries))
	keys := make([]routing.ChannelKey, 0, len(entries))
	for id, entry := range entries {
		proxyEnabled := entry.proxyEnabled == nil || *entry.proxyEnabled
		authHeader := ""
		backendVal := ""
		if entry.auth != nil {
			authHeader = entry.auth.Header
			backendVal = entry.auth.BackendValue
		}
		channels = append(channels, routing.Channel{
			ID:           id,
			Name:         entry.name,
			Format:       protocol.FormatPassthrough,
			BaseURL:      entry.baseURL,
			AuthHeader:   authHeader,
			GroupID:      "default",
			Priority:     100,
			Weight:       100,
			Enabled:      id == activeID,
			ProxyEnabled: proxyEnabled,
			Models:       []string{"*"},
		})
		keys = append(keys, routing.ChannelKey{
			ID:        id + ":key",
			ChannelID: id,
			Name:      "active",
			APIKey:    backendVal,
			Weight:    100,
			Enabled:   true,
		})
	}
	g.router.LoadSnapshot(groups, channels, keys)
}

func (g *localGateway) Close(_ context.Context) error {
	if g.client != nil {
		g.client.CloseIdleConnections()
	}
	return nil
}

// localObsAdapter bridges obslog.Service + obslog.LiveHub to relay and gateway narrow ports.
type localObsAdapter struct {
	svc      *obslog.Service
	live     *obslog.LiveHub
	maxBytes int
	logger   *slog.Logger
}

func (a *localObsAdapter) MaxPayloadBytes() int { return a.maxBytes }

func (a *localObsAdapter) StartLive(_ context.Context, in relay.LiveStartInput) relay.LiveStream {
	if a.live == nil {
		return nil
	}
	sess := a.live.Begin(obslog.LiveInit{
		RequestID:      in.RequestID,
		ChannelID:      in.ChannelID,
		ChannelName:    in.ChannelName,
		Method:         in.Method,
		Path:           in.Path,
		SourceURL:      in.SourceURL,
		UserAgent:      in.UserAgent,
		Model:          in.Model,
		RequestHeaders: in.RequestHeaders,
		RequestBody:    in.RequestBody,
		StartedAt:      in.StartedAt,
	})
	if sess == nil {
		return nil
	}
	return sess
}

func (a *localObsAdapter) ObserveExecution(ctx context.Context, rec relay.ExecutionRecord) {
	if a.svc == nil {
		return
	}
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
		TenantID:         "local",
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
		AttemptCount:     max(1, len(rec.Attempts)),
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
		a.logger.Warn("local obslog record failed", "request_id", rec.RequestID, "err", err)
	}
}

func (a *localObsAdapter) RecordPassthrough(ctx context.Context, rec gateway.LocalPassthroughRecord) {
	if a.svc == nil {
		return
	}
	err := a.svc.Record(ctx, obslog.RecordInput{
		RequestID:       rec.RequestID,
		TenantID:        "local",
		ChannelID:       rec.ProviderID,
		ChannelName:     rec.ProviderName,
		Protocol:        string(protocol.FormatPassthrough),
		Method:          rec.Method,
		Path:            rec.Path,
		StatusCode:      rec.StatusCode,
		AttemptCount:    1,
		DurationMs:      rec.Duration.Milliseconds(),
		ErrorMessage:    rec.ErrorMessage,
		RequestHeaders:  rec.RequestHeaders,
		RequestBody:     rec.RequestBody,
		ResponseHeaders: rec.ResponseHeaders,
		ResponseBody:    rec.ResponseBody,
		StartedAt:       rec.StartedAt.UTC().UnixMilli(),
		CompletedAt:     rec.CompletedAt.UTC().UnixMilli(),
	})
	if err != nil && a.logger != nil {
		a.logger.Warn("local passthrough obslog record failed", "request_id", rec.RequestID, "err", err)
	}
}

// localRoutingAdapter bridges *routing.Router to relay.Router for single-provider local mode.
type localRoutingAdapter struct {
	router *routing.Router
}

func (a localRoutingAdapter) Precheck(ctx context.Context, q relay.RouteQuery) (relay.RoutePlan, error) {
	res, err := a.router.Precheck(ctx, routing.PrecheckQuery{
		TenantID: q.TenantID, Group: q.Group, Model: q.Model, Format: q.Format,
	})
	if err != nil {
		return relay.RoutePlan{}, relay.ErrNoAvailableChannel
	}
	return relay.RoutePlan{MaxAttempts: 1, MaxGroupMultiplier: res.MaxGroupMultiplier}, nil
}

func (a localRoutingAdapter) Select(ctx context.Context, q relay.SelectQuery) (protocol.Target, error) {
	return a.router.Select(ctx, routing.SelectQuery{
		TenantID: q.TenantID, Group: q.Group, Model: q.Model, Format: q.Format, AttemptIndex: q.AttemptIndex,
	})
}

func (a localRoutingAdapter) RecordOutcome(_ protocol.Target, _ protocol.ExecutionReport, _ error) {}
