-- name: InsertObsRequestLog :exec
INSERT INTO obs_request_logs (
    request_id, trace_id, tenant_id, token_id, channel_id, channel_name,
    protocol, model, upstream_model, method, path, status_code,
    streamed, partial_stream, attempt_count,
    input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
    ttft_ms, duration_ms, error_message, payload_state, archive_key, archived_at,
    started_at, completed_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28)
ON CONFLICT (request_id) DO NOTHING;

-- name: InsertObsRequestPayload :exec
INSERT INTO obs_request_payloads (
    request_id, request_headers_json, request_body,
    response_headers_json, response_body, attempts_json, created_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (request_id) DO NOTHING;

-- name: ListObsRequestLogs :many
SELECT request_id, started_at, status_code, model, channel_name,
       duration_ms, ttft_ms, attempt_count, error_message,
       protocol, upstream_model, method, path, streamed, partial_stream,
       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
       tenant_id, token_id, channel_id, trace_id,
       payload_state, archive_key, archived_at, completed_at
FROM obs_request_logs
WHERE (sqlc.arg(tenant_id)::TEXT = '' OR tenant_id = sqlc.arg(tenant_id)::TEXT)
  AND (sqlc.arg(model)::TEXT = '' OR model = sqlc.arg(model)::TEXT)
  AND (sqlc.arg(status_code)::INTEGER = 0 OR status_code = sqlc.arg(status_code)::INTEGER)
  AND (sqlc.arg(payload_state)::TEXT = '' OR payload_state = sqlc.arg(payload_state)::TEXT)
ORDER BY started_at DESC, request_id DESC
LIMIT sqlc.arg(query_limit);

-- name: GetObsRequestLog :one
SELECT request_id, started_at, status_code, model, channel_name,
       duration_ms, ttft_ms, attempt_count, error_message,
       protocol, upstream_model, method, path, streamed, partial_stream,
       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
       tenant_id, token_id, channel_id, trace_id,
       payload_state, archive_key, archived_at, completed_at
FROM obs_request_logs
WHERE request_id = $1;

-- name: GetObsRequestPayload :one
SELECT request_id, created_at, attempts_json,
       request_body, response_body, request_headers_json, response_headers_json
FROM obs_request_payloads
WHERE request_id = $1;

-- name: ListArchiveCandidates :many
SELECT l.request_id, l.started_at,
       p.request_headers_json, p.request_body,
       p.response_headers_json, p.response_body, p.attempts_json
FROM obs_request_logs l
JOIN obs_request_payloads p ON p.request_id = l.request_id
WHERE l.payload_state = 'db'
  AND l.started_at <= sqlc.arg(before_ms)::BIGINT
ORDER BY l.started_at ASC
LIMIT sqlc.arg(batch_limit);

-- name: MarkObsRequestLogArchived :execrows
UPDATE obs_request_logs
SET payload_state = 'archived', archive_key = $1, archived_at = $2
WHERE request_id = $3 AND payload_state = 'db';

-- name: DeleteObsRequestPayload :exec
DELETE FROM obs_request_payloads
WHERE request_id = $1;

-- name: CountObsRequestPayloads :one
SELECT COUNT(*)::BIGINT AS total
FROM obs_request_payloads;

-- name: DeleteObsPayloadsBefore :exec
DELETE FROM obs_request_payloads
WHERE request_id IN (
    SELECT request_id FROM obs_request_logs WHERE started_at < sqlc.arg(before_ms)::BIGINT
);

-- name: DeleteObsLogsBefore :execrows
DELETE FROM obs_request_logs
WHERE started_at < sqlc.arg(before_ms)::BIGINT;

-- name: ListObsRequestLogsPage :many
SELECT l.request_id, l.trace_id, l.tenant_id, l.token_id, l.channel_id, l.channel_name,
       l.protocol, l.model, l.upstream_model, l.method, l.path, l.status_code,
       l.streamed, l.partial_stream, l.attempt_count,
       l.input_tokens, l.output_tokens, l.cache_read_tokens, l.cache_write_tokens, l.reasoning_tokens,
       l.ttft_ms, l.duration_ms, l.error_message, l.payload_state, l.archive_key, l.archived_at,
       l.started_at, l.completed_at,
       COALESCE(OCTET_LENGTH(p.request_body), 0)::BIGINT AS request_bytes,
       COALESCE(OCTET_LENGTH(p.response_body), 0)::BIGINT AS response_bytes
FROM obs_request_logs l
LEFT JOIN obs_request_payloads p ON p.request_id = l.request_id
WHERE (sqlc.arg(tenant_id)::TEXT = '' OR l.tenant_id = sqlc.arg(tenant_id)::TEXT)
  AND (sqlc.arg(since_ms)::BIGINT = 0 OR l.started_at >= sqlc.arg(since_ms)::BIGINT)
  AND (
      sqlc.arg(state)::TEXT = ''
      OR (sqlc.arg(state)::TEXT = 'errors' AND (l.status_code >= 400 OR l.error_message != ''))
      OR (sqlc.arg(state)::TEXT = 'completed' AND l.status_code < 400 AND l.error_message = '')
  )
  AND (sqlc.arg(method)::TEXT = '' OR l.method = sqlc.arg(method)::TEXT)
  AND (
      sqlc.arg(search_like)::TEXT = ''
      OR LOWER(l.model) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.path) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.channel_name) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.error_message) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.request_id) LIKE sqlc.arg(search_like)::TEXT
  )
  AND (
      sqlc.arg(cursor_started_at)::BIGINT = 0
      OR l.started_at < sqlc.arg(cursor_started_at)::BIGINT
      OR (l.started_at = sqlc.arg(cursor_started_at)::BIGINT AND l.request_id < sqlc.arg(cursor_id)::TEXT)
  )
ORDER BY l.started_at DESC, l.request_id DESC
LIMIT sqlc.arg(query_limit) OFFSET sqlc.arg(query_offset);

-- name: CountObsRequestLogsPage :one
SELECT COUNT(*)::BIGINT AS total
FROM obs_request_logs l
WHERE (sqlc.arg(tenant_id)::TEXT = '' OR l.tenant_id = sqlc.arg(tenant_id)::TEXT)
  AND (sqlc.arg(since_ms)::BIGINT = 0 OR l.started_at >= sqlc.arg(since_ms)::BIGINT)
  AND (
      sqlc.arg(state)::TEXT = ''
      OR (sqlc.arg(state)::TEXT = 'errors' AND (l.status_code >= 400 OR l.error_message != ''))
      OR (sqlc.arg(state)::TEXT = 'completed' AND l.status_code < 400 AND l.error_message = '')
  )
  AND (sqlc.arg(method)::TEXT = '' OR l.method = sqlc.arg(method)::TEXT)
  AND (
      sqlc.arg(search_like)::TEXT = ''
      OR LOWER(l.model) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.path) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.channel_name) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.error_message) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.request_id) LIKE sqlc.arg(search_like)::TEXT
  );

-- name: GetObsRequestLogsStats :one
SELECT
    COUNT(*)::BIGINT AS total_all,
    COALESCE(SUM(CASE WHEN status_code >= 400 OR error_message != '' THEN 1 ELSE 0 END), 0)::BIGINT AS total_errors
FROM obs_request_logs
WHERE (sqlc.arg(tenant_id)::TEXT = '' OR tenant_id = sqlc.arg(tenant_id)::TEXT);

-- name: ListObsRequestLogBuckets :many
SELECT
    ((l.started_at / sqlc.arg(bucket_ms)::BIGINT) * sqlc.arg(bucket_ms)::BIGINT)::BIGINT AS bucket_ms_start,
    COUNT(*)::BIGINT AS cnt
FROM obs_request_logs l
WHERE (sqlc.arg(tenant_id)::TEXT = '' OR l.tenant_id = sqlc.arg(tenant_id)::TEXT)
  AND l.started_at >= sqlc.arg(since_ms)::BIGINT
  AND (
      sqlc.arg(state)::TEXT = ''
      OR (sqlc.arg(state)::TEXT = 'errors' AND (l.status_code >= 400 OR l.error_message != ''))
      OR (sqlc.arg(state)::TEXT = 'completed' AND l.status_code < 400 AND l.error_message = '')
  )
  AND (sqlc.arg(method)::TEXT = '' OR l.method = sqlc.arg(method)::TEXT)
  AND (
      sqlc.arg(search_like)::TEXT = ''
      OR LOWER(l.model) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.path) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.channel_name) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.error_message) LIKE sqlc.arg(search_like)::TEXT
      OR LOWER(l.request_id) LIKE sqlc.arg(search_like)::TEXT
  )
GROUP BY 1
ORDER BY 1 ASC;
