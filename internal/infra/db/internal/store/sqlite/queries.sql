-- name: UpsertInstanceHeartbeat :exec
INSERT INTO instance_heartbeats (instance_id, role, started_at, last_heartbeat_at, status)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (instance_id) DO UPDATE SET
    last_heartbeat_at = excluded.last_heartbeat_at,
    status = excluded.status;
