-- name: InsertOrder :exec
INSERT INTO commerce_payment_orders (
    id, tenant_id, payment_provider, external_order_id, order_type,
    amount_units, plan_code, period_days, status, paid_at, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
ON CONFLICT (payment_provider, external_order_id) DO NOTHING;

-- name: GetOrderByExternal :one
SELECT id, tenant_id, payment_provider, external_order_id, order_type,
       amount_units, plan_code, period_days, status, paid_at, created_at, updated_at
FROM commerce_payment_orders
WHERE payment_provider = ? AND external_order_id = ?;

-- name: ClaimOrderPaid :execrows
UPDATE commerce_payment_orders
SET status = 'paid', paid_at = sqlc.arg(paid_at), updated_at = sqlc.arg(updated_at)
WHERE payment_provider = sqlc.arg(payment_provider)
  AND external_order_id = sqlc.arg(external_order_id)
  AND status = 'pending';

-- name: ListOrdersByTenant :many
SELECT id, tenant_id, payment_provider, external_order_id, order_type,
       amount_units, plan_code, period_days, status, paid_at, created_at, updated_at
FROM commerce_payment_orders
WHERE tenant_id = ?
ORDER BY created_at DESC, id DESC
LIMIT ?;

-- name: InsertOutboxEvent :exec
INSERT INTO outbox_events (id, topic, aggregate_id, payload_json, status, created_at, published_at)
VALUES (?, ?, ?, ?, 'pending', ?, 0);
