-- name: InsertObsRequestLog :exec
INSERT INTO obs_request_logs (
    request_id, trace_id, tenant_id, token_id, channel_id, channel_name,
    protocol, model, upstream_model, method, path, status_code,
    streamed, partial_stream, attempt_count,
    input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
    ttft_ms, duration_ms, error_message, payload_state, archive_key, archived_at,
    started_at, completed_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (request_id) DO NOTHING;

-- name: InsertObsRequestPayload :exec
INSERT INTO obs_request_payloads (
    request_id, request_headers_json, request_body,
    response_headers_json, response_body, attempts_json, created_at
)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (request_id) DO NOTHING;

-- name: ListObsRequestLogs :many
SELECT request_id, started_at, status_code, model, channel_name,
       duration_ms, ttft_ms, attempt_count, error_message,
       protocol, upstream_model, method, path, streamed, partial_stream,
       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
       tenant_id, token_id, channel_id, trace_id,
       payload_state, archive_key, archived_at, completed_at
FROM obs_request_logs
WHERE (sqlc.arg(tenant_id) = '' OR tenant_id = sqlc.arg(tenant_id))
  AND (sqlc.arg(model) = '' OR model = sqlc.arg(model))
  AND (sqlc.arg(status_code) = 0 OR status_code = sqlc.arg(status_code))
  AND (sqlc.arg(payload_state) = '' OR payload_state = sqlc.arg(payload_state))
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
WHERE request_id = ?;

-- name: GetObsRequestPayload :one
SELECT request_id, created_at, attempts_json,
       request_body, response_body, request_headers_json, response_headers_json
FROM obs_request_payloads
WHERE request_id = ?;

-- name: ListArchiveCandidates :many
SELECT l.request_id, l.started_at,
       p.request_headers_json, p.request_body,
       p.response_headers_json, p.response_body, p.attempts_json
FROM obs_request_logs l
JOIN obs_request_payloads p ON p.request_id = l.request_id
WHERE l.payload_state = 'db'
  AND l.started_at <= sqlc.arg(before_ms)
ORDER BY l.started_at ASC
LIMIT sqlc.arg(batch_limit);

-- name: MarkObsRequestLogArchived :execrows
UPDATE obs_request_logs
SET payload_state = 'archived', archive_key = ?, archived_at = ?
WHERE request_id = ? AND payload_state = 'db';

-- name: DeleteObsRequestPayload :exec
DELETE FROM obs_request_payloads
WHERE request_id = ?;

-- name: CountObsRequestPayloads :one
SELECT CAST(COUNT(*) AS INTEGER) AS total
FROM obs_request_payloads;

-- name: DeleteObsPayloadsBefore :exec
DELETE FROM obs_request_payloads
WHERE request_id IN (
    SELECT request_id FROM obs_request_logs WHERE started_at < sqlc.arg(before_ms)
);

-- name: DeleteObsLogsBefore :execrows
DELETE FROM obs_request_logs
WHERE started_at < sqlc.arg(before_ms);

-- name: ListObsRequestLogsPage :many
SELECT l.request_id, l.trace_id, l.tenant_id, l.token_id, l.channel_id, l.channel_name,
       l.protocol, l.model, l.upstream_model, l.method, l.path, l.status_code,
       l.streamed, l.partial_stream, l.attempt_count,
       l.input_tokens, l.output_tokens, l.cache_read_tokens, l.cache_write_tokens, l.reasoning_tokens,
       l.ttft_ms, l.duration_ms, l.error_message, l.payload_state, l.archive_key, l.archived_at,
       l.started_at, l.completed_at,
       CAST(COALESCE(LENGTH(p.request_body), 0) AS INTEGER) AS request_bytes,
       CAST(COALESCE(LENGTH(p.response_body), 0) AS INTEGER) AS response_bytes
FROM obs_request_logs l
LEFT JOIN obs_request_payloads p ON p.request_id = l.request_id
WHERE (sqlc.arg(tenant_id) = '' OR l.tenant_id = sqlc.arg(tenant_id))
  AND (sqlc.arg(since_ms) = 0 OR l.started_at >= sqlc.arg(since_ms))
  AND (
      sqlc.arg(state) = ''
      OR (sqlc.arg(state) = 'errors' AND (l.status_code >= 400 OR l.error_message != ''))
      OR (sqlc.arg(state) = 'completed' AND l.status_code < 400 AND l.error_message = '')
  )
  AND (sqlc.arg(method) = '' OR l.method = sqlc.arg(method))
  AND (
      sqlc.arg(search_like) = ''
      OR LOWER(l.model) LIKE sqlc.arg(search_like)
      OR LOWER(l.path) LIKE sqlc.arg(search_like)
      OR LOWER(l.channel_name) LIKE sqlc.arg(search_like)
      OR LOWER(l.error_message) LIKE sqlc.arg(search_like)
      OR LOWER(l.request_id) LIKE sqlc.arg(search_like)
  )
  AND (
      sqlc.arg(cursor_started_at) = 0
      OR l.started_at < sqlc.arg(cursor_started_at)
      OR (l.started_at = sqlc.arg(cursor_started_at) AND l.request_id < sqlc.arg(cursor_id))
  )
ORDER BY l.started_at DESC, l.request_id DESC
LIMIT sqlc.arg(query_limit) OFFSET sqlc.arg(query_offset);

-- name: CountObsRequestLogsPage :one
SELECT CAST(COUNT(*) AS INTEGER) AS total
FROM obs_request_logs l
WHERE (sqlc.arg(tenant_id) = '' OR l.tenant_id = sqlc.arg(tenant_id))
  AND (sqlc.arg(since_ms) = 0 OR l.started_at >= sqlc.arg(since_ms))
  AND (
      sqlc.arg(state) = ''
      OR (sqlc.arg(state) = 'errors' AND (l.status_code >= 400 OR l.error_message != ''))
      OR (sqlc.arg(state) = 'completed' AND l.status_code < 400 AND l.error_message = '')
  )
  AND (sqlc.arg(method) = '' OR l.method = sqlc.arg(method))
  AND (
      sqlc.arg(search_like) = ''
      OR LOWER(l.model) LIKE sqlc.arg(search_like)
      OR LOWER(l.path) LIKE sqlc.arg(search_like)
      OR LOWER(l.channel_name) LIKE sqlc.arg(search_like)
      OR LOWER(l.error_message) LIKE sqlc.arg(search_like)
      OR LOWER(l.request_id) LIKE sqlc.arg(search_like)
  );

-- name: GetObsRequestLogsStats :one
SELECT
    CAST(COUNT(*) AS INTEGER) AS total_all,
    CAST(COALESCE(SUM(CASE WHEN status_code >= 400 OR error_message != '' THEN 1 ELSE 0 END), 0) AS INTEGER) AS total_errors
FROM obs_request_logs
WHERE (sqlc.arg(tenant_id) = '' OR tenant_id = sqlc.arg(tenant_id));

-- name: ListObsRequestLogBuckets :many
SELECT
    CAST((started_at / sqlc.arg(bucket_ms)) * sqlc.arg(bucket_ms) AS INTEGER) AS bucket_ms_start,
    CAST(COUNT(*) AS INTEGER) AS cnt
FROM obs_request_logs l
WHERE (sqlc.arg(tenant_id) = '' OR l.tenant_id = sqlc.arg(tenant_id))
  AND l.started_at >= sqlc.arg(since_ms)
  AND (
      sqlc.arg(state) = ''
      OR (sqlc.arg(state) = 'errors' AND (l.status_code >= 400 OR l.error_message != ''))
      OR (sqlc.arg(state) = 'completed' AND l.status_code < 400 AND l.error_message = '')
  )
  AND (sqlc.arg(method) = '' OR l.method = sqlc.arg(method))
  AND (
      sqlc.arg(search_like) = ''
      OR LOWER(l.model) LIKE sqlc.arg(search_like)
      OR LOWER(l.path) LIKE sqlc.arg(search_like)
      OR LOWER(l.channel_name) LIKE sqlc.arg(search_like)
      OR LOWER(l.error_message) LIKE sqlc.arg(search_like)
      OR LOWER(l.request_id) LIKE sqlc.arg(search_like)
  )
GROUP BY bucket_ms_start
ORDER BY bucket_ms_start ASC;
