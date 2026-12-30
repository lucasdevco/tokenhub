-- name: ListGroups :many
SELECT id, name, multiplier, enabled, updated_at
FROM routing_groups
ORDER BY id;

-- name: UpsertGroup :exec
INSERT INTO routing_groups (id, name, multiplier, enabled, updated_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE SET
    name = EXCLUDED.name,
    multiplier = EXCLUDED.multiplier,
    enabled = EXCLUDED.enabled,
    updated_at = EXCLUDED.updated_at;

-- name: DeleteGroup :exec
DELETE FROM routing_groups WHERE id = $1;

-- name: ListChannels :many
SELECT id, name, enabled, group_id, format, base_url, priority, weight, proxy_enabled, auth_header, models_json, model_mapping_json, extra_headers_json, updated_at
FROM routing_channels
ORDER BY priority DESC, id ASC;

-- name: GetChannel :one
SELECT id, name, enabled, group_id, format, base_url, priority, weight, proxy_enabled, auth_header, models_json, model_mapping_json, extra_headers_json, updated_at
FROM routing_channels
WHERE id = $1;

-- name: UpsertChannel :exec
INSERT INTO routing_channels (
    id, name, format, base_url, auth_header, group_id, priority, weight, enabled, proxy_enabled, models_json, model_mapping_json, extra_headers_json, updated_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT (id) DO UPDATE SET
    name = EXCLUDED.name,
    format = EXCLUDED.format,
    base_url = EXCLUDED.base_url,
    auth_header = EXCLUDED.auth_header,
    group_id = EXCLUDED.group_id,
    priority = EXCLUDED.priority,
    weight = EXCLUDED.weight,
    enabled = EXCLUDED.enabled,
    proxy_enabled = EXCLUDED.proxy_enabled,
    models_json = EXCLUDED.models_json,
    model_mapping_json = EXCLUDED.model_mapping_json,
    extra_headers_json = EXCLUDED.extra_headers_json,
    updated_at = EXCLUDED.updated_at;

-- name: DeleteChannel :exec
DELETE FROM routing_channels WHERE id = $1;

-- name: ListChannelKeys :many
SELECT id, channel_id, name, enabled, weight, updated_at, api_key
FROM routing_channel_keys
ORDER BY channel_id ASC, id ASC;

-- name: ListChannelKeysByChannel :many
SELECT id, channel_id, name, enabled, weight, updated_at, api_key
FROM routing_channel_keys
WHERE channel_id = $1
ORDER BY id ASC;

-- name: UpsertChannelKey :exec
INSERT INTO routing_channel_keys (id, channel_id, name, api_key, weight, enabled, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (id) DO UPDATE SET
    channel_id = EXCLUDED.channel_id,
    name = EXCLUDED.name,
    api_key = EXCLUDED.api_key,
    weight = EXCLUDED.weight,
    enabled = EXCLUDED.enabled,
    updated_at = EXCLUDED.updated_at;

-- name: DeleteChannelKey :exec
DELETE FROM routing_channel_keys WHERE id = $1;
