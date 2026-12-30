CREATE TABLE IF NOT EXISTS instance_heartbeats (
    instance_id TEXT PRIMARY KEY,
    role TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    last_heartbeat_at INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'running'
);
CREATE INDEX IF NOT EXISTS idx_instance_heartbeats_last ON instance_heartbeats (last_heartbeat_at);
