-- name: GetRateLimitBucket :one
SELECT bucket_key, window_end, used_units
FROM rate_limit_buckets
WHERE bucket_key = $1
FOR UPDATE;

-- name: UpsertRateLimitBucket :exec
INSERT INTO rate_limit_buckets (bucket_key, window_end, used_units)
VALUES ($1, $2, $3)
ON CONFLICT (bucket_key) DO UPDATE SET
    window_end = EXCLUDED.window_end,
    used_units = EXCLUDED.used_units;

-- name: AddRateLimitUsage :exec
UPDATE rate_limit_buckets
SET used_units = used_units + $1
WHERE bucket_key = $2;

-- name: DeleteExpiredRateLimitBuckets :execrows
DELETE FROM rate_limit_buckets
WHERE window_end <= $1;
