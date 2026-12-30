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
    format TEXT NOT NULL,
    base_url TEXT NOT NULL,
    auth_header TEXT NOT NULL DEFAULT '',
    group_id TEXT NOT NULL DEFAULT 'default',
    priority INTEGER NOT NULL DEFAULT 0,
    weight INTEGER NOT NULL DEFAULT 100,
    enabled INTEGER NOT NULL DEFAULT 1,
    proxy_enabled INTEGER NOT NULL DEFAULT 1,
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
    api_key TEXT NOT NULL,
    weight INTEGER NOT NULL DEFAULT 100,
    enabled INTEGER NOT NULL DEFAULT 1,
    updated_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_routing_channel_keys_channel
    ON routing_channel_keys (channel_id, enabled);

INSERT INTO routing_groups (id, name, multiplier, enabled, updated_at)
VALUES ('default', 'Default', 1.0, 1, 0)
ON CONFLICT (id) DO NOTHING;
