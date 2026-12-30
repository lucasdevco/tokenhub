package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/infra/telemetry"
	"github.com/lucasdevco/tokenhub/internal/protocol"
)

const settleTimeout = 5 * time.Second

// Input carries authenticated request metadata and the validated ParsedRequest.
type Input struct {
	RequestID string
	TenantID  string
	UserID    string
	TokenID   string
	Group     string
	SourceURL string
	UserAgent string
	Request   protocol.ParsedRequest
}

// UseCase is the single streaming-first data-plane orchestrator.
type UseCase struct {
	router          Router
	runner          StreamRunner
	biller          Biller
	metrics         *telemetry.Metrics
	observer        ExecutionObserver
	liveObserver    LiveObserver
	maxObserveBytes int
	logger          *slog.Logger
}

// SetMetrics attaches an optional Prometheus metrics registry to the relay orchestrator.
func (u *UseCase) SetMetrics(m *telemetry.Metrics) {
	u.metrics = m
}

// SetObserver attaches an optional observability sink for DB/archive logs.
func (u *UseCase) SetObserver(obs ExecutionObserver, maxBodyBytes int) {
	u.observer = obs
	u.maxObserveBytes = maxBodyBytes
}

// SetLiveObserver attaches an optional in-memory live tail observer for active streams.
func (u *UseCase) SetLiveObserver(obs LiveObserver) {
	u.liveObserver = obs
}

func New(router Router, runner StreamRunner, biller Biller, logger *slog.Logger) (*UseCase, error) {
	if router == nil {
		return nil, errors.New("relay: router must not be nil")
	}
	if runner == nil {
		return nil, errors.New("relay: runner must not be nil")
	}
	if biller == nil {
		biller = NoopBiller{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &UseCase{
		router: router,
		runner: runner,
		biller: biller,
		logger: logger,
	}, nil
}

// Execute runs the full relay pipeline:
//  1. Pure in-memory route precheck (zero DB writes if model unreachable)
//  2. O(1) conservative input token estimate + short-tx Reserve
//  3. Optional in-memory live stream registration
//  4. Bounded retry loop with strict first-byte lock (sink.BytesWritten() == 0)
//  5. Observability persistence -> live stream close -> independent-context Settle or Release
func (u *UseCase) Execute(ctx context.Context, in Input, sink StreamSink) error {
	if sink == nil {
		return errors.New("relay: stream sink must not be nil")
	}
	if in.RequestID == "" {
		in.RequestID = telemetry.RequestID(ctx)
	}
	if in.RequestID == "" {
		in.RequestID = "req_" + uuid.NewString()
	}

	// 1. Pure in-memory precheck: no DB write or reservation if model cannot be routed.
	plan, err := u.precheck(ctx, in)
	if err != nil {
		return err
	}

	// 2. O(1) conservative upper-bound estimation + pre-flight reservation.
	res, err := u.biller.Reserve(ctx, ReserveInput{
		RequestID:            in.RequestID,
		TenantID:             in.TenantID,
		UserID:               in.UserID,
		TokenID:              in.TokenID,
		Group:                in.Group,
		Model:                in.Request.Model,
		EstimatedInputTokens: protocol.EstimateInputTokens(in.Request.RawBody),
		MaxOutputTokens:      in.Request.MaxTokens,
		Choices:              max(1, in.Request.N),
		MaxGroupMultiplier:   plan.MaxGroupMultiplier,
	})
	if err != nil {
		return err
	}
	if res.RequestID == "" {
		res.RequestID = in.RequestID
	}

	// 3. Optional in-memory live tail session (no-op when liveObserver is nil or disabled).
	start := time.Now()
	var liveStream LiveStream
	if u.liveObserver != nil {
		liveStream = u.liveObserver.StartLive(ctx, LiveStartInput{
			RequestID:      res.RequestID,
			Method:         in.Request.Method,
			Path:           in.Request.Path,
			SourceURL:      in.SourceURL,
			UserAgent:      in.UserAgent,
			Model:          in.Request.Model,
			RequestHeaders: in.Request.Headers,
			RequestBody:    in.Request.RawBody,
			StartedAt:      start,
		})
		if liveStream != nil {
			defer liveStream.Finish()
		}
	}

	// 4. Bounded attempt loop (failover allowed ONLY before first byte is written to sink).
	var tried []TriedTarget
	var lastErr error
	var lastReport protocol.ExecutionReport
	var lastTarget protocol.Target
	var lastTee *attemptTeeSink
	var attempts []AttemptRecord

	maxAttempts := plan.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}

	for attemptIdx := range maxAttempts {
		target, selErr := u.router.Select(ctx, SelectQuery{
			TenantID:     in.TenantID,
			Group:        in.Group,
			Model:        in.Request.Model,
			Format:       in.Request.Format,
			AttemptIndex: attemptIdx,
			Exclude:      tried,
		})
		if selErr != nil {
			if lastErr == nil {
				lastErr = selErr
			}
			break
		}
		tried = append(tried, TriedTarget{ChannelID: target.ChannelID, KeyID: target.KeyID})
		lastTarget = target

		attemptID := fmt.Sprintf("%s-a%d", res.RequestID, attemptIdx)
		translate := in.Request.Format.Valid() && target.Format.Valid() && in.Request.Format != target.Format
		attempt := protocol.Attempt{
			RequestID:     res.RequestID,
			AttemptID:     attemptID,
			AttemptIndex:  attemptIdx,
			IngressFormat: in.Request.Format,
			Target:        target,
			Request:       in.Request,
			Translate:     translate,
		}

		obsCap := 0
		if u.observer != nil {
			obsCap = u.maxObserveBytes
		}
		teeSink := &attemptTeeSink{downstream: sink, live: liveStream, maxBodyBytes: obsCap}
		lastTee = teeSink

		report, runErr := u.runner.ExecuteStream(ctx, attempt, teeSink)
		lastReport = report
		u.router.RecordOutcome(target, report, runErr)

		if u.observer != nil {
			errMsg := ""
			if runErr != nil {
				errMsg = runErr.Error()
			}
			attempts = append(attempts, AttemptRecord{
				AttemptID:    attemptID,
				AttemptIndex: attemptIdx,
				ChannelID:    target.ChannelID,
				ChannelName:  target.ChannelName,
				StatusCode:   report.UpstreamStatus,
				Error:        errMsg,
			})
		}

		if attemptIdx > 0 && u.metrics != nil {
			outcome := "failure"
			if runErr == nil {
				outcome = "success"
			}
			u.metrics.IncRetry(string(in.Request.Format), outcome)
		}

		if runErr == nil {
			if u.metrics != nil {
				status := report.UpstreamStatus
				if status == 0 {
					status = http.StatusOK
				}
				u.metrics.ObserveGatewayRequest(string(in.Request.Format), in.Request.Model, status, time.Since(start).Seconds())
				if report.TimeToFirstToken > 0 {
					u.metrics.ObserveTTFT(string(in.Request.Format), report.TimeToFirstToken.Seconds())
				}
			}
			// Persist to DB BEFORE closing the live stream so readers never see a gap.
			u.emitObservation(ctx, res.RequestID, in, lastTarget, report, attempts, teeSink, start, nil, false)
			if liveStream != nil {
				liveStream.Finish()
			}
			return u.finish(ctx, res, report)
		}
		lastErr = runErr

		// First-byte lock: once any byte reached the client, never transparently retry.
		if sink.BytesWritten() > 0 || !canRetry(runErr) {
			break
		}
	}

	if u.metrics != nil {
		status := lastReport.UpstreamStatus
		if status == 0 {
			status = http.StatusBadGateway
		}
		u.metrics.ObserveGatewayRequest(string(in.Request.Format), in.Request.Model, status, time.Since(start).Seconds())
	}
	u.emitObservation(ctx, res.RequestID, in, lastTarget, lastReport, attempts, lastTee, start, lastErr, sink.BytesWritten() > 0)
	if liveStream != nil {
		liveStream.Finish()
	}
	return u.resolveFailure(ctx, res, lastReport, lastErr, sink.BytesWritten() > 0)
}

func (u *UseCase) precheck(ctx context.Context, in Input) (RoutePlan, error) {
	plan, err := u.router.Precheck(ctx, RouteQuery{
		TenantID: in.TenantID,
		Group:    in.Group,
		Model:    in.Request.Model,
		Format:   in.Request.Format,
	})
	if err != nil {
		return RoutePlan{}, err
	}
	if plan.MaxAttempts <= 0 {
		return RoutePlan{}, ErrNoAvailableChannel
	}
	if plan.MaxGroupMultiplier <= 0 {
		plan.MaxGroupMultiplier = 1
	}
	return plan, nil
}

func (u *UseCase) finish(ctx context.Context, res Reservation, report protocol.ExecutionReport) error {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()

	if err := u.biller.Settle(finishCtx, res, report.Usage, SettleFlags{
		PartialStream:  report.PartialStream,
		UpstreamStatus: report.UpstreamStatus,
	}); err != nil {
		u.logger.Error("relay settlement failed after response delivery",
			"request_id", res.RequestID,
			"reservation_id", res.ReservationID,
			"err", err,
		)
	}
	return nil
}

func (u *UseCase) resolveFailure(ctx context.Context, res Reservation, report protocol.ExecutionReport, runErr error, bytesWritten bool) error {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()

	if bytesWritten {
		if err := u.biller.Settle(finishCtx, res, report.Usage, SettleFlags{
			PartialStream:  true,
			UpstreamStatus: report.UpstreamStatus,
		}); err != nil {
			u.logger.Error("relay partial-stream settlement failed",
				"request_id", res.RequestID,
				"reservation_id", res.ReservationID,
				"err", err,
			)
		}
		return runErr
	}

	reason := "upstream_failed"
	if runErr != nil {
		reason = runErr.Error()
	}
	if err := u.biller.Release(finishCtx, res, reason); err != nil {
		u.logger.Error("relay reservation release failed",
			"request_id", res.RequestID,
			"reservation_id", res.ReservationID,
			"err", err,
		)
	}
	return runErr
}

func canRetry(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var upErr *protocol.UpstreamError
	if errors.As(err, &upErr) {
		return upErr.Retryable
	}
	return false
}

func (u *UseCase) emitObservation(
	ctx context.Context,
	reqID string,
	in Input,
	target protocol.Target,
	report protocol.ExecutionReport,
	attempts []AttemptRecord,
	tee *attemptTeeSink,
	started time.Time,
	runErr error,
	partialOnErr bool,
) {
	if u.observer == nil {
		return
	}
	completed := time.Now()
	status := report.UpstreamStatus
	if status == 0 {
		if runErr == nil {
			status = http.StatusOK
		} else {
			status = http.StatusBadGateway
		}
	}
	var respHeaders map[string]string
	var respBody []byte
	if tee != nil {
		respHeaders = tee.respHeaders
		respBody = tee.respBuf.Bytes()
	}
	if len(respBody) == 0 && len(report.UpstreamErrorBody) > 0 {
		respBody = report.UpstreamErrorBody
	}
	errMsg := ""
	if runErr != nil {
		errMsg = runErr.Error()
	}
	obsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	u.observer.ObserveExecution(obsCtx, ExecutionRecord{
		RequestID:       reqID,
		TraceID:         telemetry.TraceID(ctx),
		TenantID:        in.TenantID,
		TokenID:         in.TokenID,
		ChannelID:       target.ChannelID,
		ChannelName:     target.ChannelName,
		Protocol:        in.Request.Format,
		Model:           in.Request.Model,
		UpstreamModel:   target.UpstreamModel,
		Method:          in.Request.Method,
		Path:            in.Request.Path,
		SourceURL:       in.SourceURL,
		UserAgent:       in.UserAgent,
		StatusCode:      status,
		Streamed:        report.Streamed,
		PartialStream:   report.PartialStream || partialOnErr,
		Usage:           report.Usage,
		TTFT:            report.TimeToFirstToken,
		Duration:        completed.Sub(started),
		ErrorMessage:    errMsg,
		RequestHeaders:  in.Request.Headers,
		RequestBody:     in.Request.RawBody,
		ResponseHeaders: respHeaders,
		ResponseBody:    respBody,
		Attempts:        attempts,
		StartedAt:       started,
		CompletedAt:     completed,
	})
}

type attemptTeeSink struct {
	downstream   StreamSink
	live         LiveStream
	maxBodyBytes int
	respHeaders  map[string]string
	respBuf      bytes.Buffer
}

func (s *attemptTeeSink) WriteHeader(status int, headers map[string]string) error {
	if s.maxBodyBytes > 0 && len(headers) > 0 {
		cp := make(map[string]string, len(headers))
		for k, v := range headers {
			cp[k] = v
		}
		s.respHeaders = cp
	}
	if s.live != nil {
		s.live.WriteResponseHeader(status, headers)
	}
	return s.downstream.WriteHeader(status, headers)
}

func (s *attemptTeeSink) WriteEvent(ctx context.Context, chunk []byte) error {
	if s.maxBodyBytes > 0 && s.respBuf.Len() < s.maxBodyBytes {
		remain := s.maxBodyBytes - s.respBuf.Len()
		if len(chunk) <= remain {
			_, _ = s.respBuf.Write(chunk)
		} else {
			_, _ = s.respBuf.Write(chunk[:remain])
		}
	}
	if s.live != nil {
		s.live.WriteResponseChunk(chunk)
	}
	return s.downstream.WriteEvent(ctx, chunk)
}

func (s *attemptTeeSink) Flush() error        { return s.downstream.Flush() }
func (s *attemptTeeSink) BytesWritten() int64 { return s.downstream.BytesWritten() }
