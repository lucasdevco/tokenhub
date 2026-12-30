-- name: ListActiveModelPrices :many
SELECT model, version, active, created_at, spec_json
FROM billing_model_prices
WHERE active = 1
ORDER BY model ASC;

-- name: GetLatestModelPriceVersion :one
SELECT COALESCE(MAX(version), 0)::BIGINT AS max_version
FROM billing_model_prices
WHERE model = $1;

-- name: DeactivateModelPrices :exec
UPDATE billing_model_prices
SET active = 0
WHERE model = $1 AND active = 1;

-- name: InsertModelPrice :exec
INSERT INTO billing_model_prices (model, version, spec_json, active, created_at)
VALUES ($1, $2, $3, 1, $4);

-- name: GetWallet :one
SELECT tenant_id, balance_units, reserved_units, updated_at
FROM billing_wallets
WHERE tenant_id = $1
FOR UPDATE;

-- name: UpsertWallet :exec
INSERT INTO billing_wallets (tenant_id, balance_units, reserved_units, updated_at)
VALUES ($1, $2, 0, $3)
ON CONFLICT (tenant_id) DO UPDATE SET
    balance_units = billing_wallets.balance_units + EXCLUDED.balance_units,
    updated_at = EXCLUDED.updated_at;

-- name: ReserveWalletUnits :exec
UPDATE billing_wallets
SET reserved_units = reserved_units + $1, updated_at = $2
WHERE tenant_id = $3;

-- name: SettleWalletUnits :exec
UPDATE billing_wallets
SET balance_units = balance_units - sqlc.arg(charge_units),
    reserved_units = GREATEST(0, reserved_units - sqlc.arg(release_reserved)),
    updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id);

-- name: ReleaseWalletUnits :exec
UPDATE billing_wallets
SET reserved_units = GREATEST(0, reserved_units - $1), updated_at = $2
WHERE tenant_id = $3;

-- name: GetActiveSubscriptionForTenant :one
SELECT id, tenant_id, status, plan_code, period_quota_units, used_units, reserved_units, period_start, period_end, updated_at
FROM billing_subscriptions
WHERE tenant_id = $1 AND status = 'active' AND period_start <= $2 AND period_end > $3
ORDER BY period_end ASC
LIMIT 1
FOR UPDATE;

-- name: GetSubscriptionByID :one
SELECT id, tenant_id, status, plan_code, period_quota_units, used_units, reserved_units, period_start, period_end, updated_at
FROM billing_subscriptions
WHERE id = $1
FOR UPDATE;

-- name: UpsertSubscription :exec
INSERT INTO billing_subscriptions (
    id, tenant_id, plan_code, period_quota_units, used_units, reserved_units, period_start, period_end, status, updated_at
)
VALUES ($1, $2, $3, $4, $5, 0, $6, $7, $8, $9)
ON CONFLICT (id) DO UPDATE SET
    plan_code = EXCLUDED.plan_code,
    period_quota_units = EXCLUDED.period_quota_units,
    period_start = EXCLUDED.period_start,
    period_end = EXCLUDED.period_end,
    status = EXCLUDED.status,
    updated_at = EXCLUDED.updated_at;

-- name: ReserveSubscriptionUnits :exec
UPDATE billing_subscriptions
SET reserved_units = reserved_units + $1, updated_at = $2
WHERE id = $3;

-- name: SettleSubscriptionUnits :exec
UPDATE billing_subscriptions
SET used_units = used_units + sqlc.arg(charge_units),
    reserved_units = GREATEST(0, reserved_units - sqlc.arg(release_reserved)),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id);

-- name: ReleaseSubscriptionUnits :exec
UPDATE billing_subscriptions
SET reserved_units = GREATEST(0, reserved_units - $1), updated_at = $2
WHERE id = $3;

-- name: ResetSubscriptionPeriod :execrows
UPDATE billing_subscriptions
SET used_units = 0, period_start = sqlc.arg(new_period_start), period_end = sqlc.arg(new_period_end), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND period_start <> sqlc.arg(new_period_start);

-- name: ListExpiredSubscriptions :many
SELECT id, tenant_id, status, plan_code, period_quota_units, used_units, reserved_units, period_start, period_end, updated_at
FROM billing_subscriptions
WHERE status = 'active' AND period_end <= $1
ORDER BY period_end ASC
LIMIT $2;

-- name: InsertReservation :exec
INSERT INTO billing_reservations (
    id, request_id, tenant_id, model, pricing_version, pricing_snapshot_json,
    subscription_id, reserved_sub_units, reserved_wallet_units,
    status, owner_instance_id, hard_deadline_at, usage_snapshot_json, partial_stream,
    created_at, updated_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, '', 0, $13, $14);

-- name: GetReservationByID :one
SELECT id, request_id, status, tenant_id, model, owner_instance_id,
       reserved_sub_units, reserved_wallet_units, partial_stream, hard_deadline_at,
       created_at, updated_at, subscription_id, pricing_version,
       usage_snapshot_json, pricing_snapshot_json
FROM billing_reservations
WHERE id = $1
FOR UPDATE;

-- name: TransitionReservationStatus :execrows
UPDATE billing_reservations
SET status = sqlc.arg(new_status), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status = sqlc.arg(expected_status);

-- name: TransitionReservationToSettled :execrows
UPDATE billing_reservations
SET status = 'settled', partial_stream = sqlc.arg(partial_stream), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status IN ('reserved', 'settling');

-- name: SaveReservationUsageSnapshot :execrows
UPDATE billing_reservations
SET status = 'settling', usage_snapshot_json = sqlc.arg(usage_snapshot_json), partial_stream = sqlc.arg(partial_stream), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status IN ('reserved', 'settling');

-- name: ListStaleReservations :many
SELECT r.id, r.request_id, r.status, r.tenant_id, r.model, r.owner_instance_id,
       r.reserved_sub_units, r.reserved_wallet_units, r.partial_stream, r.hard_deadline_at,
       r.created_at, r.updated_at, r.subscription_id, r.pricing_version,
       r.usage_snapshot_json, r.pricing_snapshot_json
FROM billing_reservations r
LEFT JOIN instance_heartbeats h ON h.instance_id = r.owner_instance_id
WHERE r.status IN ('reserved', 'settling')
  AND (
      r.hard_deadline_at < sqlc.arg(now_ms)
      OR h.instance_id IS NULL
      OR h.last_heartbeat_at < sqlc.arg(heartbeat_cutoff_ms)
  )
ORDER BY r.created_at ASC
LIMIT sqlc.arg(batch_limit)
FOR UPDATE OF r SKIP LOCKED;

-- name: InsertLedgerEntry :exec
INSERT INTO billing_ledger_entries (
    id, request_id, reservation_id, tenant_id, entry_type, amount_units,
    pricing_version, model, partial_stream, saturated, meta_json, created_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (request_id, entry_type) DO NOTHING;

-- name: ListLedgerEntriesByTenant :many
SELECT id, created_at, tenant_id, entry_type, amount_units,
       model, request_id, partial_stream, saturated, reservation_id,
       pricing_version, meta_json
FROM billing_ledger_entries
WHERE tenant_id = $1
ORDER BY created_at DESC, id DESC
LIMIT $2;

-- name: ListLedgerEntriesByRequest :many
SELECT id, created_at, tenant_id, entry_type, amount_units,
       model, request_id, partial_stream, saturated, reservation_id,
       pricing_version, meta_json
FROM billing_ledger_entries
WHERE request_id = $1
ORDER BY created_at ASC, id ASC;
