-- name: ListGroups :many
SELECT id, name, multiplier, enabled, updated_at
FROM routing_groups
ORDER BY id;

-- name: UpsertGroup :exec
INSERT INTO routing_groups (id, name, multiplier, enabled, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
    name = excluded.name,
    multiplier = excluded.multiplier,
    enabled = excluded.enabled,
    updated_at = excluded.updated_at;

-- name: DeleteGroup :exec
DELETE FROM routing_groups WHERE id = ?;

-- name: ListChannels :many
SELECT id, name, format, base_url, auth_header, group_id, priority, weight, enabled, proxy_enabled, models_json, model_mapping_json, extra_headers_json, updated_at
FROM routing_channels
ORDER BY priority DESC, id ASC;

-- name: GetChannel :one
SELECT id, name, format, base_url, auth_header, group_id, priority, weight, enabled, proxy_enabled, models_json, model_mapping_json, extra_headers_json, updated_at
FROM routing_channels
WHERE id = ?;

-- name: UpsertChannel :exec
INSERT INTO routing_channels (
    id, name, format, base_url, auth_header, group_id, priority, weight, enabled, proxy_enabled, models_json, model_mapping_json, extra_headers_json, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
    name = excluded.name,
    format = excluded.format,
    base_url = excluded.base_url,
    auth_header = excluded.auth_header,
    group_id = excluded.group_id,
    priority = excluded.priority,
    weight = excluded.weight,
    enabled = excluded.enabled,
    proxy_enabled = excluded.proxy_enabled,
    models_json = excluded.models_json,
    model_mapping_json = excluded.model_mapping_json,
    extra_headers_json = excluded.extra_headers_json,
    updated_at = excluded.updated_at;

-- name: DeleteChannel :exec
DELETE FROM routing_channels WHERE id = ?;

-- name: ListChannelKeys :many
SELECT id, channel_id, name, api_key, weight, enabled, updated_at
FROM routing_channel_keys
ORDER BY channel_id ASC, id ASC;

-- name: ListChannelKeysByChannel :many
SELECT id, channel_id, name, api_key, weight, enabled, updated_at
FROM routing_channel_keys
WHERE channel_id = ?
ORDER BY id ASC;

-- name: UpsertChannelKey :exec
INSERT INTO routing_channel_keys (id, channel_id, name, api_key, weight, enabled, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
    channel_id = excluded.channel_id,
    name = excluded.name,
    api_key = excluded.api_key,
    weight = excluded.weight,
    enabled = excluded.enabled,
    updated_at = excluded.updated_at;

-- name: DeleteChannelKey :exec
DELETE FROM routing_channel_keys WHERE id = ?;
