CREATE TABLE IF NOT EXISTS routing_groups (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    multiplier DOUBLE PRECISION NOT NULL DEFAULT 1.0,
    enabled INTEGER NOT NULL DEFAULT 1,
    updated_at BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS routing_channels (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    group_id TEXT NOT NULL DEFAULT 'default',
    format TEXT NOT NULL,
    base_url TEXT NOT NULL,
    priority INTEGER NOT NULL DEFAULT 0,
    weight INTEGER NOT NULL DEFAULT 100,
    proxy_enabled INTEGER NOT NULL DEFAULT 1,
    auth_header TEXT NOT NULL DEFAULT '',
    models_json TEXT NOT NULL DEFAULT '[]',
    model_mapping_json TEXT NOT NULL DEFAULT '{}',
    extra_headers_json TEXT NOT NULL DEFAULT '{}',
    updated_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_routing_channels_group_enabled
    ON routing_channels (group_id, enabled, priority DESC);

CREATE TABLE IF NOT EXISTS routing_channel_keys (
    id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL REFERENCES routing_channels(id) ON DELETE CASCADE,
    name TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    weight INTEGER NOT NULL DEFAULT 100,
    updated_at BIGINT NOT NULL,
    api_key TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_routing_channel_keys_channel
    ON routing_channel_keys (channel_id, enabled);

INSERT INTO routing_groups (id, name, multiplier, enabled, updated_at)
VALUES ('default', 'Default', 1.0, 1, 0)
ON CONFLICT (id) DO NOTHING;
