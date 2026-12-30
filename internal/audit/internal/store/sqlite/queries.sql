-- Append-only audit log queries. UPDATE and DELETE are intentionally forbidden.

-- name: InsertAuditLog :exec
INSERT INTO audit_logs (
    audit_id, occurred_at, actor_type, actor_id, tenant_id,
    action, resource_type, resource_id, before_summary, after_summary,
    result, reason_code, client_ip, user_agent, request_id, trace_id
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListAuditLogs :many
SELECT audit_id, occurred_at, result, reason_code, action,
       resource_type, resource_id, actor_type, actor_id, tenant_id,
       request_id, trace_id, client_ip, user_agent, before_summary, after_summary
FROM audit_logs
WHERE (sqlc.arg(tenant_id) = '' OR tenant_id = sqlc.arg(tenant_id))
  AND (sqlc.arg(actor_id) = '' OR actor_id = sqlc.arg(actor_id))
  AND (sqlc.arg(action) = '' OR action = sqlc.arg(action))
  AND (sqlc.arg(resource_type) = '' OR resource_type = sqlc.arg(resource_type))
  AND (sqlc.arg(resource_id) = '' OR resource_id = sqlc.arg(resource_id))
  AND (sqlc.arg(result) = '' OR result = sqlc.arg(result))
  AND (sqlc.arg(since_ms) = 0 OR occurred_at >= sqlc.arg(since_ms))
  AND (sqlc.arg(until_ms) = 0 OR occurred_at <= sqlc.arg(until_ms))
ORDER BY occurred_at DESC, audit_id DESC
LIMIT sqlc.arg(query_limit);
