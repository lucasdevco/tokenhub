package provider

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"golang.org/x/net/http/httpproxy"
)

// HTTPClientProxyEnvironment contains the effective process proxy settings.
type HTTPClientProxyEnvironment struct {
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    string
}

// ReadHTTPClientProxyEnvironment returns the effective process proxy settings.
// ALL_PROXY/all_proxy fills either scheme-specific proxy when it is unset.
func ReadHTTPClientProxyEnvironment() HTTPClientProxyEnvironment {
	cfg := proxyConfigFromEnvironment()
	return HTTPClientProxyEnvironment{
		HTTPProxy:  cfg.HTTPProxy,
		HTTPSProxy: cfg.HTTPSProxy,
		NoProxy:    cfg.NoProxy,
	}
}

// HTTPClientProxyConfig configures the upstream proxy used by outbound HTTP clients.
type HTTPClientProxyConfig struct {
	// ProxyURL forces all outbound HTTP client traffic through this proxy.
	// If set, ProxyFromEnvironment is ignored.
	ProxyURL string

	// ProxyFromEnvironment enables HTTP_PROXY, HTTPS_PROXY, ALL_PROXY, and NO_PROXY lookup.
	// Nil defaults to true.
	ProxyFromEnvironment *bool
}

func (c HTTPClientProxyConfig) proxyFromEnvironmentEnabled() bool {
	return c.ProxyFromEnvironment == nil || *c.ProxyFromEnvironment
}

func (c HTTPClientProxyConfig) proxyFunc() (func(*http.Request) (*url.URL, error), error) {
	if strings.TrimSpace(c.ProxyURL) != "" {
		u, err := ParseHTTPClientProxyURL(c.ProxyURL)
		if err != nil {
			return nil, err
		}
		return http.ProxyURL(u), nil
	}
	if c.proxyFromEnvironmentEnabled() {
		return proxyFromEnvironment, nil
	}
	return nil, nil
}

// ParseHTTPClientProxyURL parses an upstream HTTP/HTTPS/SOCKS5 proxy URL or bare host:port.
func ParseHTTPClientProxyURL(rawProxyURL string) (*url.URL, error) {
	rawProxyURL = strings.TrimSpace(rawProxyURL)
	if rawProxyURL == "" {
		return nil, nil
	}
	u, err := url.Parse(rawProxyURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		withScheme, schemeErr := url.Parse("http://" + rawProxyURL)
		if schemeErr == nil && withScheme.Scheme != "" && withScheme.Host != "" {
			u = withScheme
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("invalid HTTP client proxy URL %q: %w", rawProxyURL, err)
	}
	if u == nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid HTTP client proxy URL %q: expected absolute URL or host:port", rawProxyURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	default:
		return nil, fmt.Errorf("invalid HTTP client proxy URL %q: unsupported scheme %q", rawProxyURL, u.Scheme)
	}
}

func proxyConfigFromEnvironment() *httpproxy.Config {
	cfg := httpproxy.FromEnvironment()
	allProxy := firstEnvValue("ALL_PROXY", "all_proxy")
	if cfg.HTTPProxy == "" {
		cfg.HTTPProxy = allProxy
	}
	if cfg.HTTPSProxy == "" {
		cfg.HTTPSProxy = allProxy
	}
	return cfg
}

func firstEnvValue(names ...string) string {
	for _, name := range names {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	return ""
}

func proxyFromEnvironment(r *http.Request) (*url.URL, error) {
	if r == nil || r.URL == nil {
		return nil, nil
	}
	return proxyConfigFromEnvironment().ProxyFunc()(r.URL)
}
