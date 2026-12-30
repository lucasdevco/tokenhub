-- name: GetRateLimitBucket :one
SELECT bucket_key, window_end, used_units
FROM rate_limit_buckets
WHERE bucket_key = ?;

-- name: UpsertRateLimitBucket :exec
INSERT INTO rate_limit_buckets (bucket_key, window_end, used_units)
VALUES (?, ?, ?)
ON CONFLICT (bucket_key) DO UPDATE SET
    window_end = excluded.window_end,
    used_units = excluded.used_units;

-- name: AddRateLimitUsage :exec
UPDATE rate_limit_buckets
SET used_units = used_units + ?
WHERE bucket_key = ?;

-- name: DeleteExpiredRateLimitBuckets :execrows
DELETE FROM rate_limit_buckets
WHERE window_end <= ?;
