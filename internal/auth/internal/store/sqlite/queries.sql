-- name: InsertUser :exec
INSERT INTO auth_users (id, tenant_id, username, email, password_hash, role, enabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetUserByUsername :one
SELECT id, username, role, enabled, tenant_id, email, created_at, updated_at, password_hash
FROM auth_users
WHERE username = ?;

-- name: GetUserByID :one
SELECT id, username, role, enabled, tenant_id, email, created_at, updated_at, password_hash
FROM auth_users
WHERE id = ?;

-- name: CountUsers :one
SELECT COUNT(*) FROM auth_users;

-- name: InsertAPIToken :exec
INSERT INTO auth_api_tokens (
    id, tenant_id, user_id, name, token_prefix, token_hash, group_id,
    allowed_models_json, allowed_ips_json, quota_limit_units, used_units,
    expires_at, revoked_at, last_used_at, created_at, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, 0, ?, ?);

-- name: GetAPITokenByHash :one
SELECT id, name, token_prefix, tenant_id, group_id,
       revoked_at, expires_at, used_units, quota_limit_units, last_used_at,
       user_id, created_at, updated_at, allowed_models_json, allowed_ips_json, token_hash
FROM auth_api_tokens
WHERE token_hash = ?;

-- name: GetAPITokenByID :one
SELECT id, name, token_prefix, tenant_id, group_id,
       revoked_at, expires_at, used_units, quota_limit_units, last_used_at,
       user_id, created_at, updated_at, allowed_models_json, allowed_ips_json, token_hash
FROM auth_api_tokens
WHERE id = ?;

-- name: ListAPITokensByTenant :many
SELECT id, name, token_prefix, tenant_id, group_id,
       revoked_at, expires_at, used_units, quota_limit_units, last_used_at,
       user_id, created_at, updated_at, allowed_models_json, allowed_ips_json, token_hash
FROM auth_api_tokens
WHERE (sqlc.arg(tenant_id) = '' OR tenant_id = sqlc.arg(tenant_id))
ORDER BY created_at DESC, id DESC;

-- name: RevokeAPIToken :execrows
UPDATE auth_api_tokens
SET revoked_at = ?, updated_at = ?
WHERE id = ? AND revoked_at = 0;

-- name: TouchAPITokenLastUsed :exec
UPDATE auth_api_tokens
SET last_used_at = ?
WHERE id = ?;

-- name: InsertSession :exec
INSERT INTO auth_sessions (id, user_id, tenant_id, token_hash, reauth_at, expires_at, revoked_at, client_ip, user_agent, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?);

-- name: GetSessionByID :one
SELECT id, user_id, tenant_id, revoked_at, expires_at, reauth_at, client_ip, user_agent, created_at, updated_at, token_hash
FROM auth_sessions
WHERE id = ?;

-- name: UpdateSessionReauth :exec
UPDATE auth_sessions
SET reauth_at = ?, updated_at = ?
WHERE id = ? AND revoked_at = 0;

-- name: RevokeSession :exec
UPDATE auth_sessions
SET revoked_at = ?, updated_at = ?
WHERE id = ? AND revoked_at = 0;

-- name: InsertOAuthIdentity :exec
INSERT INTO auth_oauth_identities (id, provider, subject, user_id, email, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetOAuthIdentity :one
SELECT id, provider, subject, user_id, email, created_at, updated_at
FROM auth_oauth_identities
WHERE provider = ? AND subject = ?;

-- name: InsertPasskey :exec
INSERT INTO auth_passkeys (credential_id, user_id, name, public_key_pem, sign_count, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetPasskeyByCredentialID :one
SELECT credential_id, user_id, name, sign_count, created_at, updated_at, public_key_pem
FROM auth_passkeys
WHERE credential_id = ?;

-- name: UpdatePasskeySignCount :execrows
UPDATE auth_passkeys
SET sign_count = sqlc.arg(new_sign_count), updated_at = sqlc.arg(updated_at)
WHERE credential_id = sqlc.arg(credential_id) AND sign_count < sqlc.arg(new_sign_count);

-- name: InsertChallenge :exec
INSERT INTO auth_challenges (id, kind, user_id, payload_json, expires_at, consumed_at, created_at)
VALUES (?, ?, ?, ?, ?, 0, ?);

-- name: GetChallengeByID :one
SELECT id, kind, user_id, consumed_at, expires_at, created_at, payload_json
FROM auth_challenges
WHERE id = ?;

-- name: ConsumeChallenge :execrows
UPDATE auth_challenges
SET consumed_at = sqlc.arg(consumed_at)
WHERE id = sqlc.arg(id) AND kind = sqlc.arg(kind) AND consumed_at = 0 AND expires_at > sqlc.arg(now_ms);

-- name: UpsertRBACPolicy :exec
INSERT INTO auth_rbac_policies (role, permissions_json, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (role) DO UPDATE SET
    permissions_json = excluded.permissions_json,
    updated_at = excluded.updated_at;

-- name: ListRBACPolicies :many
SELECT role, updated_at, permissions_json
FROM auth_rbac_policies
ORDER BY role ASC;
