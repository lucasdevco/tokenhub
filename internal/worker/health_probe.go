package worker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/routing"
)

// ProbeOptions configures active upstream health probing for routing targets.
type ProbeOptions struct {
	Interval      time.Duration
	Timeout       time.Duration
	OnlyUnhealthy bool
	HTTPClient    *http.Client
	Logger        *slog.Logger
}

// NewHealthProbeJob returns a periodic Job that probes upstream channels/keys
// and updates routing's in-memory circuit breaker state via RecordProbeResult.
func NewHealthProbeJob(router *routing.Router, opts ProbeOptions) Job {
	if opts.Interval <= 0 {
		opts.Interval = 30 * time.Second
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Second
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: opts.Timeout}
	}
	return Job{
		Name:     "routing.health_probe",
		Interval: opts.Interval,
		Run: func(ctx context.Context) error {
			if router == nil {
				return nil
			}
			targets := router.ProbeTargets(opts.OnlyUnhealthy)
			for _, target := range targets {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				healthy, err := probeOne(ctx, client, opts.Timeout, target)
				router.RecordProbeResult(target.ChannelID, target.KeyID, healthy, err)
			}
			return nil
		},
	}
}

func probeOne(ctx context.Context, client *http.Client, timeout time.Duration, target routing.ProbeTarget) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	probeURL := strings.TrimRight(target.BaseURL, "/") + "/v1/models"
	if target.Format == protocol.FormatGemini {
		probeURL = strings.TrimRight(target.BaseURL, "/") + "/v1beta/models"
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return false, err
	}
	if target.AuthValue != "" {
		header := strings.TrimSpace(target.AuthHeader)
		if header == "" {
			switch target.Format {
			case protocol.FormatAnthropicMessages:
				header = "x-api-key"
			case protocol.FormatGemini:
				header = "x-goog-api-key"
			default:
				header = "Authorization"
			}
		}
		req.Header.Set(header, target.AuthValue)
	}
	if target.Format == protocol.FormatAnthropicMessages {
		req.Header.Set("anthropic-version", "2023-06-01")
	}

	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	// 2xx, 404, or 405 confirms upstream reachability and accepted credentials.
	// 401/403/429/5xx indicate auth failure, throttling, or upstream outage.
	if (resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return true, nil
	}
	return false, fmt.Errorf("probe %s returned status %d", probeURL, resp.StatusCode)
}
