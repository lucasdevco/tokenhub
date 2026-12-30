package relay

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

type fakeRouter struct {
	precheckErr error
	targets     []protocol.Target
	outcomes    []error
}

func (r *fakeRouter) Precheck(_ context.Context, _ RouteQuery) (RoutePlan, error) {
	if r.precheckErr != nil {
		return RoutePlan{}, r.precheckErr
	}
	if len(r.targets) == 0 {
		return RoutePlan{}, ErrNoAvailableChannel
	}
	return RoutePlan{MaxAttempts: len(r.targets), MaxGroupMultiplier: 1.5}, nil
}

func (r *fakeRouter) Select(_ context.Context, q SelectQuery) (protocol.Target, error) {
	if q.AttemptIndex >= len(r.targets) {
		return protocol.Target{}, ErrNoAvailableChannel
	}
	return r.targets[q.AttemptIndex], nil
}

func (r *fakeRouter) RecordOutcome(_ protocol.Target, _ protocol.ExecutionReport, err error) {
	r.outcomes = append(r.outcomes, err)
}

type fakeBiller struct {
	reserveErr    error
	reserveCalls  int
	settleCalls   int
	releaseCalls  int
	lastSettleUse protocol.Usage
	lastFlags     SettleFlags
	settleCtxErr  error
	releaseCtxErr error
}

func (b *fakeBiller) Reserve(_ context.Context, req ReserveInput) (Reservation, error) {
	b.reserveCalls++
	if b.reserveErr != nil {
		return Reservation{}, b.reserveErr
	}
	return Reservation{ReservationID: "res-1", RequestID: req.RequestID, PricingVersion: 1}, nil
}

func (b *fakeBiller) Settle(ctx context.Context, _ Reservation, usage protocol.Usage, flags SettleFlags) error {
	b.settleCalls++
	b.lastSettleUse = usage
	b.lastFlags = flags
	b.settleCtxErr = ctx.Err()
	return nil
}

func (b *fakeBiller) Release(ctx context.Context, _ Reservation, _ string) error {
	b.releaseCalls++
	b.releaseCtxErr = ctx.Err()
	return nil
}

type fakeRunner struct {
	calls int
	fn    func(ctx context.Context, attempt protocol.Attempt, sink StreamSink) (protocol.ExecutionReport, error)
}

func (r *fakeRunner) ExecuteStream(ctx context.Context, attempt protocol.Attempt, sink StreamSink) (protocol.ExecutionReport, error) {
	r.calls++
	return r.fn(ctx, attempt, sink)
}

type testSink struct {
	status int
	buf    bytes.Buffer
}

func (s *testSink) WriteHeader(status int, _ map[string]string) error { s.status = status; return nil }
func (s *testSink) WriteEvent(_ context.Context, chunk []byte) error {
	_, err := s.buf.Write(chunk)
	return err
}
func (s *testSink) Flush() error        { return nil }
func (s *testSink) BytesWritten() int64 { return int64(s.buf.Len()) }

func sampleInput() Input {
	return Input{
		RequestID: "req-test-1",
		TenantID:  "t1",
		Request: protocol.ParsedRequest{
			Format:  protocol.FormatOpenAIChat,
			Method:  http.MethodPost,
			Path:    "/v1/chat/completions",
			Model:   "gpt-4o",
			Stream:  true,
			RawBody: []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hello"}]}`),
		},
	}
}

func TestExecuteUnreachableModelZeroReserveZeroUpstream(t *testing.T) {
	router := &fakeRouter{precheckErr: ErrNoAvailableChannel}
	biller := &fakeBiller{}
	runner := &fakeRunner{fn: func(context.Context, protocol.Attempt, StreamSink) (protocol.ExecutionReport, error) {
		return protocol.ExecutionReport{}, nil
	}}
	uc, err := New(router, runner, biller, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = uc.Execute(context.Background(), sampleInput(), &testSink{})
	if !errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("expected ErrNoAvailableChannel, got %v", err)
	}
	if biller.reserveCalls != 0 || runner.calls != 0 {
		t.Fatalf("expected 0 reserve & 0 runner calls, got reserve=%d runner=%d", biller.reserveCalls, runner.calls)
	}
}

func TestExecuteInsufficientQuotaSkipsUpstream(t *testing.T) {
	router := &fakeRouter{targets: []protocol.Target{{ChannelID: "c1", Format: protocol.FormatOpenAIChat}}}
	biller := &fakeBiller{reserveErr: ErrInsufficientQuota}
	runner := &fakeRunner{fn: func(context.Context, protocol.Attempt, StreamSink) (protocol.ExecutionReport, error) {
		return protocol.ExecutionReport{}, nil
	}}
	uc, _ := New(router, runner, biller, nil)
	err := uc.Execute(context.Background(), sampleInput(), &testSink{})
	if !errors.Is(err, ErrInsufficientQuota) {
		t.Fatalf("expected ErrInsufficientQuota, got %v", err)
	}
	if biller.reserveCalls != 1 || runner.calls != 0 {
		t.Fatalf("expected reserve=1 runner=0, got reserve=%d runner=%d", biller.reserveCalls, runner.calls)
	}
}

type recordingObserver struct {
	records []ExecutionRecord
}

func (o *recordingObserver) ObserveExecution(_ context.Context, rec ExecutionRecord) {
	o.records = append(o.records, rec)
}

type fakeLiveStream struct {
	status   int
	buf      bytes.Buffer
	finished bool
}

func (s *fakeLiveStream) WriteResponseHeader(status int, _ map[string]string) { s.status = status }
func (s *fakeLiveStream) WriteResponseChunk(chunk []byte)                     { _, _ = s.buf.Write(chunk) }
func (s *fakeLiveStream) Finish()                                             { s.finished = true }

type fakeLiveObserver struct {
	stream *fakeLiveStream
}

func (o *fakeLiveObserver) StartLive(_ context.Context, _ LiveStartInput) LiveStream {
	o.stream = &fakeLiveStream{}
	return o.stream
}

func TestExecuteRetriesOn429BeforeFirstByteAndCapturesBothAttempts(t *testing.T) {
	router := &fakeRouter{targets: []protocol.Target{
		{ChannelID: "c1", ChannelName: "primary", KeyID: "k1", Format: protocol.FormatOpenAIChat, BaseURL: "https://primary.test"},
		{ChannelID: "c2", ChannelName: "backup", KeyID: "k2", Format: protocol.FormatOpenAIChat, BaseURL: "https://backup.test"},
	}}
	biller := &fakeBiller{}
	runner := &fakeRunner{fn: func(ctx context.Context, attempt protocol.Attempt, sink StreamSink) (protocol.ExecutionReport, error) {
		if attempt.AttemptIndex == 0 {
			return protocol.ExecutionReport{
				AttemptID:         attempt.AttemptID,
				UpstreamStatus:    http.StatusTooManyRequests,
				UpstreamErrorBody: []byte(`{"error":"rate limited"}`),
			}, &protocol.UpstreamError{StatusCode: http.StatusTooManyRequests, Retryable: true}
		}
		_ = sink.WriteHeader(http.StatusOK, map[string]string{"Content-Type": "text/event-stream"})
		_ = sink.WriteEvent(ctx, []byte("data: ok\n\n"))
		return protocol.ExecutionReport{
			AttemptID:      attempt.AttemptID,
			UpstreamStatus: http.StatusOK,
			Usage:          protocol.Usage{InputTokens: 10, OutputTokens: 6, TotalTokens: 16},
			FinishReason:   "stop",
		}, nil
	}}

	obs := &recordingObserver{}
	liveObs := &fakeLiveObserver{}
	uc, _ := New(router, runner, biller, nil)
	uc.SetObserver(obs, 1<<20)
	uc.SetLiveObserver(liveObs)
	sink := &testSink{}
	if err := uc.Execute(context.Background(), sampleInput(), sink); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if runner.calls != 2 || biller.settleCalls != 1 || biller.releaseCalls != 0 {
		t.Fatalf("unexpected calls: runner=%d settle=%d release=%d", runner.calls, biller.settleCalls, biller.releaseCalls)
	}
	if biller.lastSettleUse.OutputTokens != 6 || biller.lastFlags.PartialStream {
		t.Fatalf("unexpected settlement: usage=%+v flags=%+v", biller.lastSettleUse, biller.lastFlags)
	}
	if sink.status != http.StatusOK || sink.buf.String() != "data: ok\n\n" {
		t.Fatalf("unexpected sink output: status=%d body=%q", sink.status, sink.buf.String())
	}
	if len(obs.records) != 1 || len(obs.records[0].Attempts) != 2 {
		t.Fatalf("expected 1 observed execution with 2 attempts, got %+v", obs.records)
	}
	if liveObs.stream == nil || !liveObs.stream.finished || liveObs.stream.buf.String() != "data: ok\n\n" {
		t.Fatalf("expected live stream to receive chunks and finish, got %+v", liveObs.stream)
	}
}

func TestExecuteFirstByteLockAndPartialStreamSettlementOnCancel(t *testing.T) {
	router := &fakeRouter{targets: []protocol.Target{
		{ChannelID: "c1", Format: protocol.FormatOpenAIChat},
		{ChannelID: "c2", Format: protocol.FormatOpenAIChat},
	}}
	biller := &fakeBiller{}
	ctx, cancel := context.WithCancel(context.Background())

	runner := &fakeRunner{fn: func(ctx context.Context, attempt protocol.Attempt, sink StreamSink) (protocol.ExecutionReport, error) {
		_ = sink.WriteHeader(http.StatusOK, map[string]string{"Content-Type": "text/event-stream"})
		_ = sink.WriteEvent(ctx, []byte("data: partial\n\n"))
		cancel() // simulate client disconnect mid-stream
		return protocol.ExecutionReport{
			AttemptID:      attempt.AttemptID,
			UpstreamStatus: http.StatusOK,
			Usage:          protocol.Usage{InputTokens: 10, OutputTokens: 3},
			PartialStream:  true,
		}, context.Canceled
	}}

	uc, _ := New(router, runner, biller, nil)
	err := uc.Execute(ctx, sampleInput(), &testSink{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if runner.calls != 1 {
		t.Fatalf("first-byte lock violated: runner called %d times", runner.calls)
	}
	if biller.settleCalls != 1 || biller.releaseCalls != 0 {
		t.Fatalf("expected partial settle without release, got settle=%d release=%d", biller.settleCalls, biller.releaseCalls)
	}
	if !biller.lastFlags.PartialStream || biller.lastSettleUse.OutputTokens != 3 {
		t.Fatalf("expected partial_stream usage=3, got flags=%+v usage=%+v", biller.lastFlags, biller.lastSettleUse)
	}
	if biller.settleCtxErr != nil {
		t.Fatalf("settlement context was canceled instead of using WithoutCancel: %v", biller.settleCtxErr)
	}
}

func TestExecuteAllAttemptsFailBeforeFirstByteReleasesReservation(t *testing.T) {
	router := &fakeRouter{targets: []protocol.Target{{ChannelID: "c1", Format: protocol.FormatOpenAIChat}}}
	biller := &fakeBiller{}
	runner := &fakeRunner{fn: func(context.Context, protocol.Attempt, StreamSink) (protocol.ExecutionReport, error) {
		return protocol.ExecutionReport{UpstreamStatus: http.StatusBadGateway}, &protocol.UpstreamError{StatusCode: http.StatusBadGateway, Retryable: true}
	}}

	uc, _ := New(router, runner, biller, nil)
	err := uc.Execute(context.Background(), sampleInput(), &testSink{})
	if err == nil {
		t.Fatal("expected error")
	}
	if biller.releaseCalls != 1 || biller.settleCalls != 0 || biller.releaseCtxErr != nil {
		t.Fatalf("expected 1 release with live ctx, got release=%d settle=%d ctxErr=%v", biller.releaseCalls, biller.settleCalls, biller.releaseCtxErr)
	}
}
