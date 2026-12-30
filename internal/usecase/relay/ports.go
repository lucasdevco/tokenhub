// Package relay implements the single streaming-first data-plane orchestration
// entry point: in-memory route precheck -> conservative O(1) reservation ->
// per-attempt capture & bounded failover -> first-byte lock -> independent-context
// settlement or release.
package relay

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

// StreamSink is aliased to protocol.StreamSink so internal/provider structurally
// implements StreamRunner without importing internal/usecase/relay.
type StreamSink = protocol.StreamSink

// StreamRunner executes one upstream attempt and enforces the non-2xx sink isolation contract.
type StreamRunner interface {
	ExecuteStream(ctx context.Context, attempt protocol.Attempt, sink StreamSink) (protocol.ExecutionReport, error)
}

var (
	ErrNoAvailableChannel = errors.New("relay: no available upstream channel for model")
	ErrInsufficientQuota  = errors.New("relay: insufficient quota or balance")
	ErrForbidden          = errors.New("relay: access denied for requested model or group")
)

// RouteQuery carries immutable routing parameters for in-memory precheck.
type RouteQuery struct {
	TenantID string
	Group    string
	Model    string
	Format   protocol.Format
}

// RoutePlan is returned by Router.Precheck from an immutable memory snapshot.
type RoutePlan struct {
	MaxAttempts        int
	MaxGroupMultiplier float64
}

// TriedTarget identifies an already-attempted (channel, key) pair to exclude on retry.
type TriedTarget struct {
	ChannelID string
	KeyID     string
}

// SelectQuery requests the next candidate upstream target for attempt index AttemptIndex.
type SelectQuery struct {
	TenantID     string
	Group        string
	Model        string
	Format       protocol.Format
	AttemptIndex int
	Exclude      []TriedTarget
}

// Router resolves upstream targets from a lock-free snapshot and records attempt outcomes.
type Router interface {
	Precheck(ctx context.Context, q RouteQuery) (RoutePlan, error)
	Select(ctx context.Context, q SelectQuery) (protocol.Target, error)
	RecordOutcome(target protocol.Target, report protocol.ExecutionReport, err error)
}

// ReserveInput captures pre-flight quota reservation parameters.
type ReserveInput struct {
	RequestID            string
	TenantID             string
	UserID               string
	TokenID              string
	Group                string
	Model                string
	EstimatedInputTokens int64
	MaxOutputTokens      int64
	Choices              int
	MaxGroupMultiplier   float64
}

// Reservation is the handle returned by Biller.Reserve for subsequent Settle or Release.
type Reservation struct {
	ReservationID  string
	RequestID      string
	PricingVersion int64
}

// SettleFlags marks partial or abnormal stream completion for billing & audit.
type SettleFlags struct {
	PartialStream  bool
	UpstreamStatus int
}

// Biller is the narrow billing consumer interface: local mode uses NoopBiller,
// server mode injects the transactional billing service in Stage 4.
type Biller interface {
	Reserve(ctx context.Context, req ReserveInput) (Reservation, error)
	Settle(ctx context.Context, res Reservation, usage protocol.Usage, flags SettleFlags) error
	Release(ctx context.Context, res Reservation, reason string) error
}

// NoopBiller is a zero-DB-write Biller for local observer mode and Stage 2 server wiring.
type NoopBiller struct{}

func (NoopBiller) Reserve(_ context.Context, req ReserveInput) (Reservation, error) {
	return Reservation{RequestID: req.RequestID}, nil
}

func (NoopBiller) Settle(_ context.Context, _ Reservation, _ protocol.Usage, _ SettleFlags) error {
	return nil
}

func (NoopBiller) Release(_ context.Context, _ Reservation, _ string) error {
	return nil
}

// AttemptRecord captures per-attempt summary data for server observability logging.
type AttemptRecord struct {
	AttemptID    string
	AttemptIndex int
	ChannelID    string
	ChannelName  string
	StatusCode   int
	Error        string
}

// ExecutionRecord summarizes one completed relay execution for observability sinks.
type ExecutionRecord struct {
	RequestID       string
	TraceID         string
	TenantID        string
	TokenID         string
	ChannelID       string
	ChannelName     string
	Protocol        protocol.Format
	Model           string
	UpstreamModel   string
	Method          string
	Path            string
	SourceURL       string
	UserAgent       string
	StatusCode      int
	Streamed        bool
	PartialStream   bool
	Usage           protocol.Usage
	TTFT            time.Duration
	Duration        time.Duration
	ErrorMessage    string
	RequestHeaders  http.Header
	RequestBody     []byte
	ResponseHeaders map[string]string
	ResponseBody    []byte
	Attempts        []AttemptRecord
	StartedAt       time.Time
	CompletedAt     time.Time
}

// ExecutionObserver is the narrow consumer-side hook for recording observability logs
// without coupling internal/usecase/relay to internal/obslog.
type ExecutionObserver interface {
	ObserveExecution(ctx context.Context, rec ExecutionRecord)
}

// LiveStartInput seeds an optional in-memory live tail session when a request starts.
type LiveStartInput struct {
	RequestID      string
	ChannelID      string
	ChannelName    string
	Method         string
	Path           string
	SourceURL      string
	UserAgent      string
	Model          string
	RequestHeaders http.Header
	RequestBody    []byte
	StartedAt      time.Time
}

// LiveStream receives real-time response headers and chunks for in-memory tailing.
type LiveStream interface {
	WriteResponseHeader(status int, headers map[string]string)
	WriteResponseChunk(chunk []byte)
	Finish()
}

// LiveObserver optionally creates an in-memory LiveStream for active requests.
type LiveObserver interface {
	StartLive(ctx context.Context, in LiveStartInput) LiveStream
}
