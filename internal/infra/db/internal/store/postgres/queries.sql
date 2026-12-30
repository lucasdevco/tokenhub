-- name: UpsertInstanceHeartbeat :exec
INSERT INTO instance_heartbeats (instance_id, role, started_at, last_heartbeat_at, status)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (instance_id) DO UPDATE SET
    last_heartbeat_at = EXCLUDED.last_heartbeat_at,
    status = EXCLUDED.status;
