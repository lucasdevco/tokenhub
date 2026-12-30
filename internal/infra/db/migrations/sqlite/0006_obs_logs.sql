CREATE TABLE IF NOT EXISTS obs_request_logs (
    request_id TEXT PRIMARY KEY,
    started_at INTEGER NOT NULL,
    status_code INTEGER NOT NULL DEFAULT 0,
    model TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    duration_ms INTEGER NOT NULL DEFAULT 0,
    ttft_ms INTEGER NOT NULL DEFAULT 0,
    attempt_count INTEGER NOT NULL DEFAULT 1,
    error_message TEXT NOT NULL DEFAULT '',
    protocol TEXT NOT NULL DEFAULT '',
    upstream_model TEXT NOT NULL DEFAULT '',
    method TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '',
    streamed INTEGER NOT NULL DEFAULT 0,
    partial_stream INTEGER NOT NULL DEFAULT 0,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens INTEGER NOT NULL DEFAULT 0,
    tenant_id TEXT NOT NULL DEFAULT '',
    token_id TEXT NOT NULL DEFAULT '',
    channel_id TEXT NOT NULL DEFAULT '',
    trace_id TEXT NOT NULL DEFAULT '',
    payload_state TEXT NOT NULL DEFAULT 'none',
    archive_key TEXT NOT NULL DEFAULT '',
    archived_at INTEGER NOT NULL DEFAULT 0,
    completed_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_obs_request_logs_started_at
    ON obs_request_logs (started_at DESC);
CREATE INDEX IF NOT EXISTS idx_obs_request_logs_tenant_started
    ON obs_request_logs (tenant_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_obs_request_logs_model_started
    ON obs_request_logs (model, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_obs_request_logs_payload_state
    ON obs_request_logs (payload_state, started_at ASC);

CREATE TABLE IF NOT EXISTS obs_request_payloads (
    request_id TEXT PRIMARY KEY,
    created_at INTEGER NOT NULL,
    attempts_json TEXT NOT NULL DEFAULT '[]',
    request_body TEXT NOT NULL DEFAULT '',
    response_body TEXT NOT NULL DEFAULT '',
    request_headers_json TEXT NOT NULL DEFAULT '{}',
    response_headers_json TEXT NOT NULL DEFAULT '{}'
);

CREATE INDEX IF NOT EXISTS idx_obs_request_payloads_created_at
    ON obs_request_payloads (created_at ASC);
