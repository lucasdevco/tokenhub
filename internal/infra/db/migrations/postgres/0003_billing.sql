CREATE TABLE IF NOT EXISTS billing_model_prices (
    model TEXT NOT NULL,
    version BIGINT NOT NULL,
    active INTEGER NOT NULL DEFAULT 1,
    created_at BIGINT NOT NULL,
    spec_json TEXT NOT NULL,
    PRIMARY KEY (model, version)
);

CREATE INDEX IF NOT EXISTS idx_billing_model_prices_active
    ON billing_model_prices (active, model);

CREATE TABLE IF NOT EXISTS billing_wallets (
    tenant_id TEXT PRIMARY KEY,
    balance_units BIGINT NOT NULL DEFAULT 0,
    reserved_units BIGINT NOT NULL DEFAULT 0,
    updated_at BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS billing_subscriptions (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'active',
    plan_code TEXT NOT NULL,
    period_quota_units BIGINT NOT NULL,
    used_units BIGINT NOT NULL DEFAULT 0,
    reserved_units BIGINT NOT NULL DEFAULT 0,
    period_start BIGINT NOT NULL,
    period_end BIGINT NOT NULL,
    updated_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_billing_subscriptions_tenant_active
    ON billing_subscriptions (tenant_id, status, period_end);

CREATE TABLE IF NOT EXISTS billing_reservations (
    id TEXT PRIMARY KEY,
    request_id TEXT NOT NULL UNIQUE,
    status TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    model TEXT NOT NULL,
    owner_instance_id TEXT NOT NULL,
    reserved_sub_units BIGINT NOT NULL DEFAULT 0,
    reserved_wallet_units BIGINT NOT NULL DEFAULT 0,
    partial_stream INTEGER NOT NULL DEFAULT 0,
    hard_deadline_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    subscription_id TEXT NOT NULL DEFAULT '',
    pricing_version BIGINT NOT NULL,
    usage_snapshot_json TEXT NOT NULL DEFAULT '',
    pricing_snapshot_json TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_billing_reservations_open
    ON billing_reservations (status, owner_instance_id, hard_deadline_at);

CREATE TABLE IF NOT EXISTS billing_ledger_entries (
    id TEXT PRIMARY KEY,
    created_at BIGINT NOT NULL,
    tenant_id TEXT NOT NULL,
    entry_type TEXT NOT NULL,
    amount_units BIGINT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    request_id TEXT NOT NULL,
    partial_stream INTEGER NOT NULL DEFAULT 0,
    saturated INTEGER NOT NULL DEFAULT 0,
    reservation_id TEXT NOT NULL DEFAULT '',
    pricing_version BIGINT NOT NULL DEFAULT 0,
    meta_json TEXT NOT NULL DEFAULT '{}',
    UNIQUE (request_id, entry_type)
);

CREATE INDEX IF NOT EXISTS idx_billing_ledger_tenant_time
    ON billing_ledger_entries (tenant_id, created_at DESC);
