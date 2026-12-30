package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	pgstore "github.com/lucasdevco/tokenhub/internal/billing/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/billing/internal/store/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/protocol"
)

var (
	ErrModelPriceNotFound  = errors.New("billing: model price not configured")
	ErrInsufficientBalance = errors.New("billing: insufficient subscription quota and wallet balance")
	ErrChargeLimitExceeded = errors.New("billing: estimated charge exceeds single-request limit")
	ErrDuplicateRequest    = errors.New("billing: reservation already exists for request_id")
)

const (
	defaultMaxStreamDuration = 30 * time.Minute
	defaultDeadlineGrace     = 5 * time.Minute
	defaultHeartbeatStale    = 30 * time.Second
)

// ServiceOptions configures the billing Service.
type ServiceOptions struct {
	InstanceID           string
	MaxStreamDuration    time.Duration
	DeadlineGrace        time.Duration
	MaxSingleChargeUnits int64
	Now                  func() time.Time
	Logger               *slog.Logger
}

type Wallet struct {
	TenantID      string `json:"tenant_id"`
	BalanceUnits  int64  `json:"balance_units"`
	ReservedUnits int64  `json:"reserved_units"`
	UpdatedAt     int64  `json:"updated_at"`
}

type Subscription struct {
	ID               string `json:"id"`
	TenantID         string `json:"tenant_id"`
	PlanCode         string `json:"plan_code"`
	PeriodQuotaUnits int64  `json:"period_quota_units"`
	UsedUnits        int64  `json:"used_units"`
	ReservedUnits    int64  `json:"reserved_units"`
	PeriodStart      int64  `json:"period_start"`
	PeriodEnd        int64  `json:"period_end"`
	Status           string `json:"status"`
	UpdatedAt        int64  `json:"updated_at"`
}

type LedgerEntry struct {
	ID             string `json:"id"`
	RequestID      string `json:"request_id"`
	ReservationID  string `json:"reservation_id"`
	TenantID       string `json:"tenant_id"`
	EntryType      string `json:"entry_type"`
	AmountUnits    int64  `json:"amount_units"`
	PricingVersion int64  `json:"pricing_version"`
	Model          string `json:"model"`
	PartialStream  bool   `json:"partial_stream"`
	Saturated      bool   `json:"saturated"`
	MetaJSON       string `json:"meta_json"`
	CreatedAt      int64  `json:"created_at"`
}

type ReserveInput struct {
	RequestID            string
	TenantID             string
	Model                string
	EstimatedInputTokens int64
	MaxOutputTokens      int64
	Choices              int
	MaxGroupMultiplier   float64
}

type Reservation struct {
	ReservationID  string
	RequestID      string
	PricingVersion int64
}

type SettleFlags struct {
	PartialStream  bool
	UpstreamStatus int
}

type RecoveryReport struct {
	Settled  int
	Released int
	Failed   int
}

type frozenPricingSnapshot struct {
	Price           ModelPrice `json:"price"`
	GroupMultiplier float64    `json:"group_multiplier"`
}

type compactUsageSnapshot struct {
	In   int64 `json:"i"`
	Out  int64 `json:"o"`
	CR   int64 `json:"cr,omitempty"`
	CW5  int64 `json:"c5,omitempty"`
	CW1  int64 `json:"c1,omitempty"`
	Reas int64 `json:"r,omitempty"`
	Tool int64 `json:"t,omitempty"`
	Part bool  `json:"p,omitempty"`
}

// PricingSnapshot is an immutable map of active model prices swapped atomically.
type PricingSnapshot struct {
	Version int64
	Prices  map[string]ModelPrice
}

// Service manages versioned pricing snapshots, dual-funding reservations,
// immutable ledger settlement, and dead-instance stale reservation recovery.
type Service struct {
	store             *db.Store
	sq                *sqlitestore.Queries
	pg                *pgstore.Queries
	instanceID        string
	maxStreamDuration time.Duration
	deadlineGrace     time.Duration
	maxSingleCharge   int64
	now               func() time.Time
	logger            *slog.Logger
	pricing           atomic.Pointer[PricingSnapshot]
	pricingVersion    atomic.Int64
}

func NewService(store *db.Store, opts ServiceOptions) (*Service, error) {
	if store == nil {
		return nil, errors.New("billing: db store must not be nil")
	}
	instanceID := strings.TrimSpace(opts.InstanceID)
	if instanceID == "" {
		instanceID = "srv-" + uuid.NewString()
	}
	maxStream := opts.MaxStreamDuration
	if maxStream <= 0 {
		maxStream = defaultMaxStreamDuration
	}
	grace := opts.DeadlineGrace
	if grace <= 0 {
		grace = defaultDeadlineGrace
	}
	maxCharge := opts.MaxSingleChargeUnits
	if maxCharge <= 0 {
		maxCharge = DefaultMaxSingleChargeUnits
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	svc := &Service{
		store:             store,
		sq:                sqlitestore.New(store.DB()),
		pg:                pgstore.New(store.DB()),
		instanceID:        instanceID,
		maxStreamDuration: maxStream,
		deadlineGrace:     grace,
		maxSingleCharge:   maxCharge,
		now:               nowFn,
		logger:            logger,
	}
	svc.pricing.Store(&PricingSnapshot{Prices: map[string]ModelPrice{}})
	return svc, nil
}

// ReloadPricing loads all active model prices from Core DB and atomically swaps the snapshot.
func (s *Service) ReloadPricing(ctx context.Context) (int64, error) {
	prices, err := s.ListModelPrices(ctx)
	if err != nil {
		return 0, err
	}
	return s.LoadPricingSnapshot(prices), nil
}

// LoadPricingSnapshot replaces the in-memory pricing snapshot atomically.
func (s *Service) LoadPricingSnapshot(prices []ModelPrice) int64 {
	m := make(map[string]ModelPrice, len(prices))
	for _, p := range prices {
		m[p.Model] = p
	}
	ver := s.pricingVersion.Add(1)
	s.pricing.Store(&PricingSnapshot{Version: ver, Prices: m})
	return ver
}

func (s *Service) lookupPrice(model string) (ModelPrice, bool) {
	snap := s.pricing.Load()
	if p, ok := snap.Prices[model]; ok {
		return p, true
	}
	if p, ok := snap.Prices["*"]; ok {
		p.Model = model
		return p, true
	}
	return ModelPrice{}, false
}

// Reserve freezes conservative estimated funds across subscription (first) and wallet (remainder)
// inside a single short DB transaction, locking the active pricing_version and owner_instance_id.
func (s *Service) Reserve(ctx context.Context, req ReserveInput) (Reservation, error) {
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = "req_" + uuid.NewString()
	}
	if strings.TrimSpace(req.TenantID) == "" {
		req.TenantID = "default"
	}
	price, ok := s.lookupPrice(req.Model)
	if !ok {
		return Reservation{}, ErrModelPriceNotFound
	}
	groupMult := req.MaxGroupMultiplier
	if groupMult <= 0 {
		groupMult = 1.0
	}
	est, err := CalculateReserveCost(price, req.EstimatedInputTokens, req.MaxOutputTokens, req.Choices, groupMult, s.maxSingleCharge)
	if err != nil {
		return Reservation{}, err
	}

	snapBytes, err := json.Marshal(frozenPricingSnapshot{Price: price, GroupMultiplier: groupMult})
	if err != nil {
		return Reservation{}, err
	}
	resID := "res_" + uuid.NewString()
	nowMs := s.now().UTC().UnixMilli()
	hardDeadlineMs := s.now().UTC().Add(s.maxStreamDuration + s.deadlineGrace).UnixMilli()

	err = s.store.InTx(ctx, func(tx db.Tx) error {
		var subID string
		var subAvail int64
		sub, subErr := s.getActiveSubscriptionTx(ctx, tx, req.TenantID, nowMs)
		if subErr == nil {
			subID = sub.ID
			subAvail = max(0, sub.PeriodQuotaUnits-sub.UsedUnits-sub.ReservedUnits)
		} else if !errors.Is(subErr, sql.ErrNoRows) {
			return subErr
		}

		var walletAvail int64
		wallet, wErr := s.getWalletTx(ctx, tx, req.TenantID)
		if wErr == nil {
			walletAvail = max(0, wallet.BalanceUnits-wallet.ReservedUnits)
		} else if !errors.Is(wErr, sql.ErrNoRows) {
			return wErr
		}

		need := est.TotalUnits
		if subAvail+walletAvail < need {
			return ErrInsufficientBalance
		}

		subReserve := min(need, subAvail)
		walletReserve := need - subReserve

		if subReserve > 0 {
			if err := s.reserveSubTx(ctx, tx, subID, subReserve, nowMs); err != nil {
				return err
			}
		}
		if walletReserve > 0 {
			if err := s.reserveWalletTx(ctx, tx, req.TenantID, walletReserve, nowMs); err != nil {
				return err
			}
		}
		if err := s.insertReservationTx(ctx, tx, reservationRow{
			ID:                  resID,
			RequestID:           req.RequestID,
			TenantID:            req.TenantID,
			Model:               req.Model,
			PricingVersion:      price.Version,
			PricingSnapshotJSON: string(snapBytes),
			SubscriptionID:      subID,
			ReservedSubUnits:    subReserve,
			ReservedWalletUnits: walletReserve,
			Status:              "reserved",
			OwnerInstanceID:     s.instanceID,
			HardDeadlineAt:      hardDeadlineMs,
			CreatedAt:           nowMs,
			UpdatedAt:           nowMs,
		}); err != nil {
			if isUniqueViolation(err) {
				return ErrDuplicateRequest
			}
			return err
		}
		return nil
	})
	if err != nil {
		return Reservation{}, err
	}
	return Reservation{
		ReservationID:  resID,
		RequestID:      req.RequestID,
		PricingVersion: price.Version,
	}, nil
}

// Settle idempotently finalizes a reservation using the exact pricing snapshot frozen at
// Reserve time, refunding unused reserves or charging any delta, and writing immutable ledger rows.
func (s *Service) Settle(ctx context.Context, res Reservation, usage protocol.Usage, flags SettleFlags) error {
	nowMs := s.now().UTC().UnixMilli()
	return s.store.InTx(ctx, func(tx db.Tx) error {
		row, err := s.getReservationTx(ctx, tx, res.ReservationID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		// Atomic conditional transition: only 'reserved' or 'settling' can become 'settled'.
		affected, err := s.transitionToSettledTx(ctx, tx, row.ID, flags.PartialStream, nowMs)
		if err != nil {
			return err
		}
		if affected == 0 {
			// Already settled or already released — idempotent no-op.
			return nil
		}

		var frozen frozenPricingSnapshot
		if err := json.Unmarshal([]byte(row.PricingSnapshotJSON), &frozen); err != nil {
			return fmt.Errorf("billing: decode frozen pricing snapshot: %w", err)
		}
		actual := CalculateActualCost(frozen.Price, usage, frozen.GroupMultiplier, s.maxSingleCharge)
		if actual.Saturated {
			s.logger.Warn("billing charge saturated at max single charge",
				"request_id", row.RequestID,
				"reservation_id", row.ID,
				"tenant_id", row.TenantID,
				"amount_units", actual.TotalUnits,
			)
		}

		// Split actual cost: use subscription up to its available+reserved capacity, remainder to wallet.
		var subCharge, walletCharge int64
		if row.SubscriptionID != "" && actual.TotalUnits > 0 {
			sub, subErr := s.getSubscriptionByIDTx(ctx, tx, row.SubscriptionID)
			if subErr == nil {
				// Available capacity for this request includes its own reserved share.
				subCap := max(0, sub.PeriodQuotaUnits-sub.UsedUnits-sub.ReservedUnits+row.ReservedSubUnits)
				subCharge = min(actual.TotalUnits, subCap)
			}
		}
		walletCharge = actual.TotalUnits - subCharge

		if row.SubscriptionID != "" && (row.ReservedSubUnits > 0 || subCharge > 0) {
			if err := s.settleSubTx(ctx, tx, row.SubscriptionID, subCharge, row.ReservedSubUnits, nowMs); err != nil {
				return err
			}
		}
		if row.ReservedWalletUnits > 0 || walletCharge > 0 {
			// Ensure wallet row exists when charging extra beyond a subscription-only reserve.
			if walletCharge > 0 && row.ReservedWalletUnits == 0 {
				if err := s.upsertWalletTx(ctx, tx, row.TenantID, 0, nowMs); err != nil {
					return err
				}
			}
			if err := s.settleWalletTx(ctx, tx, row.TenantID, walletCharge, row.ReservedWalletUnits, nowMs); err != nil {
				return err
			}
		}

		metaBytes, _ := json.Marshal(map[string]any{
			"input_tokens":    usage.InputTokens,
			"output_tokens":   usage.OutputTokens,
			"upstream_status": flags.UpstreamStatus,
		})
		if subCharge > 0 {
			if err := s.insertLedgerTx(ctx, tx, LedgerEntry{
				ID:             "led_" + uuid.NewString(),
				RequestID:      row.RequestID,
				ReservationID:  row.ID,
				TenantID:       row.TenantID,
				EntryType:      "charge_sub",
				AmountUnits:    subCharge,
				PricingVersion: row.PricingVersion,
				Model:          row.Model,
				PartialStream:  flags.PartialStream,
				Saturated:      actual.Saturated,
				MetaJSON:       string(metaBytes),
				CreatedAt:      nowMs,
			}); err != nil {
				return err
			}
		}
		if walletCharge > 0 || (subCharge == 0 && actual.TotalUnits == 0) {
			if err := s.insertLedgerTx(ctx, tx, LedgerEntry{
				ID:             "led_" + uuid.NewString(),
				RequestID:      row.RequestID,
				ReservationID:  row.ID,
				TenantID:       row.TenantID,
				EntryType:      "charge_wallet",
				AmountUnits:    walletCharge,
				PricingVersion: row.PricingVersion,
				Model:          row.Model,
				PartialStream:  flags.PartialStream,
				Saturated:      actual.Saturated,
				MetaJSON:       string(metaBytes),
				CreatedAt:      nowMs,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// SaveUsageSnapshot persists a compact (<200B) usage snapshot onto the reservation row
// and moves its status to 'settling' so the background recovery worker can complete settlement.
func (s *Service) SaveUsageSnapshot(ctx context.Context, reservationID string, usage protocol.Usage, partialStream bool) error {
	raw, err := json.Marshal(compactUsageSnapshot{
		In:   usage.InputTokens,
		Out:  usage.OutputTokens,
		CR:   usage.CacheReadTokens,
		CW5:  usage.CacheWrite5mTokens,
		CW1:  usage.CacheWrite1hTokens,
		Reas: usage.ReasoningTokens,
		Tool: usage.ToolCalls,
		Part: partialStream,
	})
	if err != nil {
		return err
	}
	nowMs := s.now().UTC().UnixMilli()
	return s.store.InTx(ctx, func(tx db.Tx) error {
		if tx.Dialect() == db.DialectPostgres {
			_, err := s.pg.WithTx(tx.SQLTx()).SaveReservationUsageSnapshot(ctx, pgstore.SaveReservationUsageSnapshotParams{
				UsageSnapshotJson: string(raw),
				PartialStream:     boolToInt32(partialStream),
				UpdatedAt:         nowMs,
				ID:                reservationID,
			})
			return err
		}
		_, err := s.sq.WithTx(tx.SQLTx()).SaveReservationUsageSnapshot(ctx, sqlitestore.SaveReservationUsageSnapshotParams{
			UsageSnapshotJson: string(raw),
			PartialStream:     boolToInt64(partialStream),
			UpdatedAt:         nowMs,
			ID:                reservationID,
		})
		return err
	})
}

// Release idempotently releases an unsettled 'reserved' hold and returns funds to subscription/wallet.
func (s *Service) Release(ctx context.Context, res Reservation, _ string) error {
	return s.releaseWithStatus(ctx, res.ReservationID, "released")
}

func (s *Service) releaseWithStatus(ctx context.Context, reservationID, targetStatus string) error {
	nowMs := s.now().UTC().UnixMilli()
	return s.store.InTx(ctx, func(tx db.Tx) error {
		row, err := s.getReservationTx(ctx, tx, reservationID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		affected, err := s.transitionStatusTx(ctx, tx, row.ID, "reserved", targetStatus, nowMs)
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
		if row.SubscriptionID != "" && row.ReservedSubUnits > 0 {
			if err := s.releaseSubTx(ctx, tx, row.SubscriptionID, row.ReservedSubUnits, nowMs); err != nil {
				return err
			}
		}
		if row.ReservedWalletUnits > 0 {
			if err := s.releaseWalletTx(ctx, tx, row.TenantID, row.ReservedWalletUnits, nowMs); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecoverStaleReservations reclaims open reservations owned by dead instances (stale/missing
// heartbeat) or past hard_deadline_at. Active streams owned by live instances are never touched.
func (s *Service) RecoverStaleReservations(ctx context.Context, heartbeatStaleAfter time.Duration) (RecoveryReport, error) {
	if heartbeatStaleAfter <= 0 {
		heartbeatStaleAfter = defaultHeartbeatStale
	}
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	cutoffMs := now.Add(-heartbeatStaleAfter).UnixMilli()

	var stale []reservationRow
	err := s.store.InTx(ctx, func(tx db.Tx) error {
		var listErr error
		stale, listErr = s.listStaleReservationsTx(ctx, tx, nowMs, cutoffMs, 100)
		return listErr
	})
	if err != nil {
		return RecoveryReport{}, err
	}

	var report RecoveryReport
	for _, row := range stale {
		if strings.TrimSpace(row.UsageSnapshotJSON) != "" {
			var snap compactUsageSnapshot
			if err := json.Unmarshal([]byte(row.UsageSnapshotJSON), &snap); err == nil {
				usage := protocol.Usage{
					InputTokens:        snap.In,
					OutputTokens:       snap.Out,
					CacheReadTokens:    snap.CR,
					CacheWrite5mTokens: snap.CW5,
					CacheWrite1hTokens: snap.CW1,
					ReasoningTokens:    snap.Reas,
					ToolCalls:          snap.Tool,
				}
				if err := s.Settle(ctx, Reservation{
					ReservationID:  row.ID,
					RequestID:      row.RequestID,
					PricingVersion: row.PricingVersion,
				}, usage, SettleFlags{PartialStream: snap.Part}); err != nil {
					report.Failed++
					continue
				}
				report.Settled++
				continue
			}
		}
		if err := s.releaseWithStatus(ctx, row.ID, "expired_released"); err != nil {
			report.Failed++
			continue
		}
		report.Released++
	}
	return report, nil
}

// --- Admin / Commerce / Query helpers ---

func (s *Service) SaveModelPrice(ctx context.Context, p ModelPrice) (int64, error) {
	var ver int64
	err := s.store.InTx(ctx, func(tx db.Tx) error {
		var txErr error
		ver, txErr = s.SaveModelPriceTx(ctx, tx, p)
		return txErr
	})
	if err != nil {
		return 0, err
	}
	_, _ = s.ReloadPricing(ctx)
	return ver, nil
}

func (s *Service) SaveModelPriceTx(ctx context.Context, tx db.Tx, p ModelPrice) (int64, error) {
	if err := ValidateModelPrice(p); err != nil {
		return 0, err
	}
	nowMs := s.now().UTC().UnixMilli()
	var latest int64
	var err error
	if tx.Dialect() == db.DialectPostgres {
		latest, err = s.pg.WithTx(tx.SQLTx()).GetLatestModelPriceVersion(ctx, p.Model)
	} else {
		latest, err = s.sq.WithTx(tx.SQLTx()).GetLatestModelPriceVersion(ctx, p.Model)
	}
	if err != nil {
		return 0, err
	}
	nextVer := latest + 1
	p.Version = nextVer
	specBytes, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	if tx.Dialect() == db.DialectPostgres {
		q := s.pg.WithTx(tx.SQLTx())
		if err := q.DeactivateModelPrices(ctx, p.Model); err != nil {
			return 0, err
		}
		if err := q.InsertModelPrice(ctx, pgstore.InsertModelPriceParams{
			Model: p.Model, Version: nextVer, SpecJson: string(specBytes), CreatedAt: nowMs,
		}); err != nil {
			return 0, err
		}
		return nextVer, nil
	}
	q := s.sq.WithTx(tx.SQLTx())
	if err := q.DeactivateModelPrices(ctx, p.Model); err != nil {
		return 0, err
	}
	if err := q.InsertModelPrice(ctx, sqlitestore.InsertModelPriceParams{
		Model: p.Model, Version: nextVer, SpecJson: string(specBytes), CreatedAt: nowMs,
	}); err != nil {
		return 0, err
	}
	return nextVer, nil
}

func (s *Service) ListModelPrices(ctx context.Context) ([]ModelPrice, error) {
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListActiveModelPrices(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]ModelPrice, 0, len(rows))
		for _, r := range rows {
			var p ModelPrice
			if json.Unmarshal([]byte(r.SpecJson), &p) == nil {
				p.Model = r.Model
				p.Version = r.Version
				out = append(out, p)
			}
		}
		return out, nil
	}
	rows, err := s.sq.ListActiveModelPrices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ModelPrice, 0, len(rows))
	for _, r := range rows {
		var p ModelPrice
		if json.Unmarshal([]byte(r.SpecJson), &p) == nil {
			p.Model = r.Model
			p.Version = r.Version
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *Service) CreditWallet(ctx context.Context, tenantID string, deltaUnits int64, requestID, entryType string) error {
	return s.store.InTx(ctx, func(tx db.Tx) error {
		return s.CreditWalletTx(ctx, tx, tenantID, deltaUnits, requestID, entryType)
	})
}

func (s *Service) CreditWalletTx(ctx context.Context, tx db.Tx, tenantID string, deltaUnits int64, requestID, entryType string) error {
	if strings.TrimSpace(tenantID) == "" {
		return errors.New("billing: tenant_id is required")
	}
	if entryType == "" {
		entryType = "topup"
	}
	if requestID == "" {
		requestID = "adj_" + uuid.NewString()
	}
	nowMs := s.now().UTC().UnixMilli()
	if err := s.upsertWalletTx(ctx, tx, tenantID, deltaUnits, nowMs); err != nil {
		return err
	}
	return s.insertLedgerTx(ctx, tx, LedgerEntry{
		ID:          "led_" + uuid.NewString(),
		RequestID:   requestID,
		TenantID:    tenantID,
		EntryType:   entryType,
		AmountUnits: deltaUnits,
		MetaJSON:    "{}",
		CreatedAt:   nowMs,
	})
}

func (s *Service) GetWallet(ctx context.Context, tenantID string) (Wallet, error) {
	if s.store.Dialect() == db.DialectPostgres {
		row, err := s.pg.GetWallet(ctx, tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return Wallet{TenantID: tenantID}, nil
		}
		if err != nil {
			return Wallet{}, err
		}
		return Wallet{TenantID: row.TenantID, BalanceUnits: row.BalanceUnits, ReservedUnits: row.ReservedUnits, UpdatedAt: row.UpdatedAt}, nil
	}
	row, err := s.sq.GetWallet(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return Wallet{TenantID: tenantID}, nil
	}
	if err != nil {
		return Wallet{}, err
	}
	return Wallet{TenantID: row.TenantID, BalanceUnits: row.BalanceUnits, ReservedUnits: row.ReservedUnits, UpdatedAt: row.UpdatedAt}, nil
}

func (s *Service) GrantSubscription(ctx context.Context, sub Subscription) error {
	return s.store.InTx(ctx, func(tx db.Tx) error { return s.GrantSubscriptionTx(ctx, tx, sub) })
}

func (s *Service) GrantSubscriptionTx(ctx context.Context, tx db.Tx, sub Subscription) error {
	if strings.TrimSpace(sub.ID) == "" {
		sub.ID = "sub_" + uuid.NewString()
	}
	if sub.Status == "" {
		sub.Status = "active"
	}
	nowMs := s.now().UTC().UnixMilli()
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).UpsertSubscription(ctx, pgstore.UpsertSubscriptionParams{
			ID: sub.ID, TenantID: sub.TenantID, PlanCode: sub.PlanCode,
			PeriodQuotaUnits: sub.PeriodQuotaUnits, UsedUnits: sub.UsedUnits,
			PeriodStart: sub.PeriodStart, PeriodEnd: sub.PeriodEnd, Status: sub.Status, UpdatedAt: nowMs,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).UpsertSubscription(ctx, sqlitestore.UpsertSubscriptionParams{
		ID: sub.ID, TenantID: sub.TenantID, PlanCode: sub.PlanCode,
		PeriodQuotaUnits: sub.PeriodQuotaUnits, UsedUnits: sub.UsedUnits,
		PeriodStart: sub.PeriodStart, PeriodEnd: sub.PeriodEnd, Status: sub.Status, UpdatedAt: nowMs,
	})
}

func (s *Service) ResetSubscriptionPeriodTx(ctx context.Context, tx db.Tx, subID string, newStart, newEnd int64) (bool, error) {
	nowMs := s.now().UTC().UnixMilli()
	var n int64
	var err error
	if tx.Dialect() == db.DialectPostgres {
		n, err = s.pg.WithTx(tx.SQLTx()).ResetSubscriptionPeriod(ctx, pgstore.ResetSubscriptionPeriodParams{
			NewPeriodStart: newStart, NewPeriodEnd: newEnd, UpdatedAt: nowMs, ID: subID,
		})
	} else {
		n, err = s.sq.WithTx(tx.SQLTx()).ResetSubscriptionPeriod(ctx, sqlitestore.ResetSubscriptionPeriodParams{
			NewPeriodStart: newStart, NewPeriodEnd: newEnd, UpdatedAt: nowMs, ID: subID,
		})
	}
	return n > 0, err
}

func (s *Service) ListExpiredSubscriptions(ctx context.Context, nowMs int64, limit int) ([]Subscription, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListExpiredSubscriptions(ctx, pgstore.ListExpiredSubscriptionsParams{
			PeriodEnd: nowMs, Limit: int32(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]Subscription, 0, len(rows))
		for _, r := range rows {
			out = append(out, Subscription{
				ID: r.ID, TenantID: r.TenantID, PlanCode: r.PlanCode,
				PeriodQuotaUnits: r.PeriodQuotaUnits, UsedUnits: r.UsedUnits,
				ReservedUnits: r.ReservedUnits, PeriodStart: r.PeriodStart,
				PeriodEnd: r.PeriodEnd, Status: r.Status, UpdatedAt: r.UpdatedAt,
			})
		}
		return out, nil
	}
	rows, err := s.sq.ListExpiredSubscriptions(ctx, sqlitestore.ListExpiredSubscriptionsParams{
		PeriodEnd: nowMs, Limit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Subscription, 0, len(rows))
	for _, r := range rows {
		out = append(out, Subscription{
			ID: r.ID, TenantID: r.TenantID, PlanCode: r.PlanCode,
			PeriodQuotaUnits: r.PeriodQuotaUnits, UsedUnits: r.UsedUnits,
			ReservedUnits: r.ReservedUnits, PeriodStart: r.PeriodStart,
			PeriodEnd: r.PeriodEnd, Status: r.Status, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Service) ListLedgerEntriesByRequest(ctx context.Context, requestID string) ([]LedgerEntry, error) {
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListLedgerEntriesByRequest(ctx, requestID)
		if err != nil {
			return nil, err
		}
		out := make([]LedgerEntry, 0, len(rows))
		for _, r := range rows {
			out = append(out, LedgerEntry{
				ID: r.ID, RequestID: r.RequestID, ReservationID: r.ReservationID, TenantID: r.TenantID,
				EntryType: r.EntryType, AmountUnits: r.AmountUnits, PricingVersion: r.PricingVersion,
				Model: r.Model, PartialStream: r.PartialStream != 0, Saturated: r.Saturated != 0,
				MetaJSON: r.MetaJson, CreatedAt: r.CreatedAt,
			})
		}
		return out, nil
	}
	rows, err := s.sq.ListLedgerEntriesByRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	out := make([]LedgerEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, LedgerEntry{
			ID: r.ID, RequestID: r.RequestID, ReservationID: r.ReservationID, TenantID: r.TenantID,
			EntryType: r.EntryType, AmountUnits: r.AmountUnits, PricingVersion: r.PricingVersion,
			Model: r.Model, PartialStream: r.PartialStream != 0, Saturated: r.Saturated != 0,
			MetaJSON: r.MetaJson, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

func (s *Service) ListLedgerEntries(ctx context.Context, tenantID string, limit int) ([]LedgerEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListLedgerEntriesByTenant(ctx, pgstore.ListLedgerEntriesByTenantParams{
			TenantID: tenantID, Limit: int32(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]LedgerEntry, 0, len(rows))
		for _, r := range rows {
			out = append(out, LedgerEntry{
				ID: r.ID, RequestID: r.RequestID, ReservationID: r.ReservationID, TenantID: r.TenantID,
				EntryType: r.EntryType, AmountUnits: r.AmountUnits, PricingVersion: r.PricingVersion,
				Model: r.Model, PartialStream: r.PartialStream != 0, Saturated: r.Saturated != 0,
				MetaJSON: r.MetaJson, CreatedAt: r.CreatedAt,
			})
		}
		return out, nil
	}
	rows, err := s.sq.ListLedgerEntriesByTenant(ctx, sqlitestore.ListLedgerEntriesByTenantParams{
		TenantID: tenantID, Limit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]LedgerEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, LedgerEntry{
			ID: r.ID, RequestID: r.RequestID, ReservationID: r.ReservationID, TenantID: r.TenantID,
			EntryType: r.EntryType, AmountUnits: r.AmountUnits, PricingVersion: r.PricingVersion,
			Model: r.Model, PartialStream: r.PartialStream != 0, Saturated: r.Saturated != 0,
			MetaJSON: r.MetaJson, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// --- Dialect-dispatched internal store helpers ---

type reservationRow struct {
	ID                  string
	RequestID           string
	TenantID            string
	Model               string
	PricingVersion      int64
	PricingSnapshotJSON string
	SubscriptionID      string
	ReservedSubUnits    int64
	ReservedWalletUnits int64
	Status              string
	OwnerInstanceID     string
	HardDeadlineAt      int64
	UsageSnapshotJSON   string
	PartialStream       bool
	CreatedAt           int64
	UpdatedAt           int64
}

func (s *Service) getWalletTx(ctx context.Context, tx db.Tx, tenantID string) (Wallet, error) {
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetWallet(ctx, tenantID)
		return Wallet{TenantID: r.TenantID, BalanceUnits: r.BalanceUnits, ReservedUnits: r.ReservedUnits, UpdatedAt: r.UpdatedAt}, err
	}
	r, err := s.sq.WithTx(tx.SQLTx()).GetWallet(ctx, tenantID)
	return Wallet{TenantID: r.TenantID, BalanceUnits: r.BalanceUnits, ReservedUnits: r.ReservedUnits, UpdatedAt: r.UpdatedAt}, err
}

func (s *Service) upsertWalletTx(ctx context.Context, tx db.Tx, tenantID string, delta, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).UpsertWallet(ctx, pgstore.UpsertWalletParams{
			TenantID: tenantID, BalanceUnits: delta, UpdatedAt: nowMs,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).UpsertWallet(ctx, sqlitestore.UpsertWalletParams{
		TenantID: tenantID, BalanceUnits: delta, UpdatedAt: nowMs,
	})
}

func (s *Service) reserveWalletTx(ctx context.Context, tx db.Tx, tenantID string, units, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).ReserveWalletUnits(ctx, pgstore.ReserveWalletUnitsParams{
			ReservedUnits: units, UpdatedAt: nowMs, TenantID: tenantID,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).ReserveWalletUnits(ctx, sqlitestore.ReserveWalletUnitsParams{
		ReservedUnits: units, UpdatedAt: nowMs, TenantID: tenantID,
	})
}

func (s *Service) settleWalletTx(ctx context.Context, tx db.Tx, tenantID string, charge, releaseReserved, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).SettleWalletUnits(ctx, pgstore.SettleWalletUnitsParams{
			ChargeUnits: charge, ReleaseReserved: releaseReserved, UpdatedAt: nowMs, TenantID: tenantID,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).SettleWalletUnits(ctx, sqlitestore.SettleWalletUnitsParams{
		ChargeUnits: charge, ReleaseReserved: releaseReserved, UpdatedAt: nowMs, TenantID: tenantID,
	})
}

func (s *Service) releaseWalletTx(ctx context.Context, tx db.Tx, tenantID string, units, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).ReleaseWalletUnits(ctx, pgstore.ReleaseWalletUnitsParams{
			ReservedUnits: units, UpdatedAt: nowMs, TenantID: tenantID,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).ReleaseWalletUnits(ctx, sqlitestore.ReleaseWalletUnitsParams{
		ReservedUnits: units, UpdatedAt: nowMs, TenantID: tenantID,
	})
}

func (s *Service) getActiveSubscriptionTx(ctx context.Context, tx db.Tx, tenantID string, nowMs int64) (Subscription, error) {
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetActiveSubscriptionForTenant(ctx, pgstore.GetActiveSubscriptionForTenantParams{
			TenantID: tenantID, PeriodStart: nowMs, PeriodEnd: nowMs,
		})
		return Subscription{ID: r.ID, TenantID: r.TenantID, PlanCode: r.PlanCode, PeriodQuotaUnits: r.PeriodQuotaUnits, UsedUnits: r.UsedUnits, ReservedUnits: r.ReservedUnits, PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd, Status: r.Status, UpdatedAt: r.UpdatedAt}, err
	}
	r, err := s.sq.WithTx(tx.SQLTx()).GetActiveSubscriptionForTenant(ctx, sqlitestore.GetActiveSubscriptionForTenantParams{
		TenantID: tenantID, PeriodStart: nowMs, PeriodEnd: nowMs,
	})
	return Subscription{ID: r.ID, TenantID: r.TenantID, PlanCode: r.PlanCode, PeriodQuotaUnits: r.PeriodQuotaUnits, UsedUnits: r.UsedUnits, ReservedUnits: r.ReservedUnits, PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd, Status: r.Status, UpdatedAt: r.UpdatedAt}, err
}

func (s *Service) getSubscriptionByIDTx(ctx context.Context, tx db.Tx, id string) (Subscription, error) {
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetSubscriptionByID(ctx, id)
		return Subscription{ID: r.ID, TenantID: r.TenantID, PlanCode: r.PlanCode, PeriodQuotaUnits: r.PeriodQuotaUnits, UsedUnits: r.UsedUnits, ReservedUnits: r.ReservedUnits, PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd, Status: r.Status, UpdatedAt: r.UpdatedAt}, err
	}
	r, err := s.sq.WithTx(tx.SQLTx()).GetSubscriptionByID(ctx, id)
	return Subscription{ID: r.ID, TenantID: r.TenantID, PlanCode: r.PlanCode, PeriodQuotaUnits: r.PeriodQuotaUnits, UsedUnits: r.UsedUnits, ReservedUnits: r.ReservedUnits, PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd, Status: r.Status, UpdatedAt: r.UpdatedAt}, err
}

func (s *Service) reserveSubTx(ctx context.Context, tx db.Tx, id string, units, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).ReserveSubscriptionUnits(ctx, pgstore.ReserveSubscriptionUnitsParams{
			ReservedUnits: units, UpdatedAt: nowMs, ID: id,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).ReserveSubscriptionUnits(ctx, sqlitestore.ReserveSubscriptionUnitsParams{
		ReservedUnits: units, UpdatedAt: nowMs, ID: id,
	})
}

func (s *Service) settleSubTx(ctx context.Context, tx db.Tx, id string, charge, releaseReserved, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).SettleSubscriptionUnits(ctx, pgstore.SettleSubscriptionUnitsParams{
			ChargeUnits: charge, ReleaseReserved: releaseReserved, UpdatedAt: nowMs, ID: id,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).SettleSubscriptionUnits(ctx, sqlitestore.SettleSubscriptionUnitsParams{
		ChargeUnits: charge, ReleaseReserved: releaseReserved, UpdatedAt: nowMs, ID: id,
	})
}

func (s *Service) releaseSubTx(ctx context.Context, tx db.Tx, id string, units, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).ReleaseSubscriptionUnits(ctx, pgstore.ReleaseSubscriptionUnitsParams{
			ReservedUnits: units, UpdatedAt: nowMs, ID: id,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).ReleaseSubscriptionUnits(ctx, sqlitestore.ReleaseSubscriptionUnitsParams{
		ReservedUnits: units, UpdatedAt: nowMs, ID: id,
	})
}

func (s *Service) insertReservationTx(ctx context.Context, tx db.Tx, r reservationRow) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).InsertReservation(ctx, pgstore.InsertReservationParams{
			ID: r.ID, RequestID: r.RequestID, TenantID: r.TenantID, Model: r.Model,
			PricingVersion: r.PricingVersion, PricingSnapshotJson: r.PricingSnapshotJSON,
			SubscriptionID: r.SubscriptionID, ReservedSubUnits: r.ReservedSubUnits,
			ReservedWalletUnits: r.ReservedWalletUnits, Status: r.Status,
			OwnerInstanceID: r.OwnerInstanceID, HardDeadlineAt: r.HardDeadlineAt,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).InsertReservation(ctx, sqlitestore.InsertReservationParams{
		ID: r.ID, RequestID: r.RequestID, TenantID: r.TenantID, Model: r.Model,
		PricingVersion: r.PricingVersion, PricingSnapshotJson: r.PricingSnapshotJSON,
		SubscriptionID: r.SubscriptionID, ReservedSubUnits: r.ReservedSubUnits,
		ReservedWalletUnits: r.ReservedWalletUnits, Status: r.Status,
		OwnerInstanceID: r.OwnerInstanceID, HardDeadlineAt: r.HardDeadlineAt,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	})
}

func (s *Service) getReservationTx(ctx context.Context, tx db.Tx, id string) (reservationRow, error) {
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetReservationByID(ctx, id)
		return reservationRow{
			ID: r.ID, RequestID: r.RequestID, TenantID: r.TenantID, Model: r.Model,
			PricingVersion: r.PricingVersion, PricingSnapshotJSON: r.PricingSnapshotJson,
			SubscriptionID: r.SubscriptionID, ReservedSubUnits: r.ReservedSubUnits,
			ReservedWalletUnits: r.ReservedWalletUnits, Status: r.Status,
			OwnerInstanceID: r.OwnerInstanceID, HardDeadlineAt: r.HardDeadlineAt,
			UsageSnapshotJSON: r.UsageSnapshotJson, PartialStream: r.PartialStream != 0,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		}, err
	}
	r, err := s.sq.WithTx(tx.SQLTx()).GetReservationByID(ctx, id)
	return reservationRow{
		ID: r.ID, RequestID: r.RequestID, TenantID: r.TenantID, Model: r.Model,
		PricingVersion: r.PricingVersion, PricingSnapshotJSON: r.PricingSnapshotJson,
		SubscriptionID: r.SubscriptionID, ReservedSubUnits: r.ReservedSubUnits,
		ReservedWalletUnits: r.ReservedWalletUnits, Status: r.Status,
		OwnerInstanceID: r.OwnerInstanceID, HardDeadlineAt: r.HardDeadlineAt,
		UsageSnapshotJSON: r.UsageSnapshotJson, PartialStream: r.PartialStream != 0,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}, err
}

func (s *Service) transitionStatusTx(ctx context.Context, tx db.Tx, id, expected, next string, nowMs int64) (int64, error) {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).TransitionReservationStatus(ctx, pgstore.TransitionReservationStatusParams{
			NewStatus: next, UpdatedAt: nowMs, ID: id, ExpectedStatus: expected,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).TransitionReservationStatus(ctx, sqlitestore.TransitionReservationStatusParams{
		NewStatus: next, UpdatedAt: nowMs, ID: id, ExpectedStatus: expected,
	})
}

func (s *Service) transitionToSettledTx(ctx context.Context, tx db.Tx, id string, partial bool, nowMs int64) (int64, error) {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).TransitionReservationToSettled(ctx, pgstore.TransitionReservationToSettledParams{
			PartialStream: boolToInt32(partial), UpdatedAt: nowMs, ID: id,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).TransitionReservationToSettled(ctx, sqlitestore.TransitionReservationToSettledParams{
		PartialStream: boolToInt64(partial), UpdatedAt: nowMs, ID: id,
	})
}

func (s *Service) listStaleReservationsTx(ctx context.Context, tx db.Tx, nowMs, cutoffMs int64, limit int) ([]reservationRow, error) {
	if tx.Dialect() == db.DialectPostgres {
		rows, err := s.pg.WithTx(tx.SQLTx()).ListStaleReservations(ctx, pgstore.ListStaleReservationsParams{
			NowMs: nowMs, HeartbeatCutoffMs: cutoffMs, BatchLimit: int32(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]reservationRow, 0, len(rows))
		for _, r := range rows {
			out = append(out, reservationRow{
				ID: r.ID, RequestID: r.RequestID, TenantID: r.TenantID, Model: r.Model,
				PricingVersion: r.PricingVersion, PricingSnapshotJSON: r.PricingSnapshotJson,
				SubscriptionID: r.SubscriptionID, ReservedSubUnits: r.ReservedSubUnits,
				ReservedWalletUnits: r.ReservedWalletUnits, Status: r.Status,
				OwnerInstanceID: r.OwnerInstanceID, HardDeadlineAt: r.HardDeadlineAt,
				UsageSnapshotJSON: r.UsageSnapshotJson, PartialStream: r.PartialStream != 0,
				CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
			})
		}
		return out, nil
	}
	rows, err := s.sq.WithTx(tx.SQLTx()).ListStaleReservations(ctx, sqlitestore.ListStaleReservationsParams{
		NowMs: nowMs, HeartbeatCutoffMs: cutoffMs, BatchLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]reservationRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, reservationRow{
			ID: r.ID, RequestID: r.RequestID, TenantID: r.TenantID, Model: r.Model,
			PricingVersion: r.PricingVersion, PricingSnapshotJSON: r.PricingSnapshotJson,
			SubscriptionID: r.SubscriptionID, ReservedSubUnits: r.ReservedSubUnits,
			ReservedWalletUnits: r.ReservedWalletUnits, Status: r.Status,
			OwnerInstanceID: r.OwnerInstanceID, HardDeadlineAt: r.HardDeadlineAt,
			UsageSnapshotJSON: r.UsageSnapshotJson, PartialStream: r.PartialStream != 0,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *Service) insertLedgerTx(ctx context.Context, tx db.Tx, e LedgerEntry) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).InsertLedgerEntry(ctx, pgstore.InsertLedgerEntryParams{
			ID: e.ID, RequestID: e.RequestID, ReservationID: e.ReservationID, TenantID: e.TenantID,
			EntryType: e.EntryType, AmountUnits: e.AmountUnits, PricingVersion: e.PricingVersion,
			Model: e.Model, PartialStream: boolToInt32(e.PartialStream), Saturated: boolToInt32(e.Saturated),
			MetaJson: e.MetaJSON, CreatedAt: e.CreatedAt,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).InsertLedgerEntry(ctx, sqlitestore.InsertLedgerEntryParams{
		ID: e.ID, RequestID: e.RequestID, ReservationID: e.ReservationID, TenantID: e.TenantID,
		EntryType: e.EntryType, AmountUnits: e.AmountUnits, PricingVersion: e.PricingVersion,
		Model: e.Model, PartialStream: boolToInt64(e.PartialStream), Saturated: boolToInt64(e.Saturated),
		MetaJson: e.MetaJSON, CreatedAt: e.CreatedAt,
	})
}

func boolToInt32(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate key")
}
