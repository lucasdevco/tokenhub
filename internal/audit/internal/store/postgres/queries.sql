-- Append-only audit log queries. UPDATE and DELETE are intentionally forbidden.

-- name: InsertAuditLog :exec
INSERT INTO audit_logs (
    audit_id, occurred_at, actor_type, actor_id, tenant_id,
    action, resource_type, resource_id, before_summary, after_summary,
    result, reason_code, client_ip, user_agent, request_id, trace_id
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16);

-- name: ListAuditLogs :many
SELECT audit_id, occurred_at, actor_type, actor_id, tenant_id,
       action, resource_type, resource_id, before_summary, after_summary,
       result, reason_code, client_ip, user_agent, request_id, trace_id
FROM audit_logs
WHERE (sqlc.arg(tenant_id)::TEXT = '' OR tenant_id = sqlc.arg(tenant_id)::TEXT)
  AND (sqlc.arg(actor_id)::TEXT = '' OR actor_id = sqlc.arg(actor_id)::TEXT)
  AND (sqlc.arg(action)::TEXT = '' OR action = sqlc.arg(action)::TEXT)
  AND (sqlc.arg(resource_type)::TEXT = '' OR resource_type = sqlc.arg(resource_type)::TEXT)
  AND (sqlc.arg(resource_id)::TEXT = '' OR resource_id = sqlc.arg(resource_id)::TEXT)
  AND (sqlc.arg(result)::TEXT = '' OR result = sqlc.arg(result)::TEXT)
  AND (sqlc.arg(since_ms)::BIGINT = 0 OR occurred_at >= sqlc.arg(since_ms)::BIGINT)
  AND (sqlc.arg(until_ms)::BIGINT = 0 OR occurred_at <= sqlc.arg(until_ms)::BIGINT)
ORDER BY occurred_at DESC, audit_id DESC
LIMIT sqlc.arg(query_limit);
