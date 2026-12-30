CREATE TABLE IF NOT EXISTS instance_heartbeats (
    instance_id TEXT PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'running',
    last_heartbeat_at INTEGER NOT NULL,
    role TEXT NOT NULL,
    started_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_instance_heartbeats_last ON instance_heartbeats (last_heartbeat_at);
