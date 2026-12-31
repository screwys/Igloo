-- name: QueueRetentionJob :exec
INSERT INTO retention_jobs (kind, target, requested_at_ms)
VALUES ($1, $2, $3)
ON CONFLICT (kind, target) DO UPDATE
SET requested_at_ms = GREATEST(excluded.requested_at_ms, retention_jobs.requested_at_ms + 1);

-- X trims wait until the Android app has reported which posts it keeps.
-- name: ListRetentionJobs :many
SELECT kind, target, requested_at_ms FROM retention_jobs
WHERE kind = 'videos' OR EXISTS (SELECT 1 FROM android_feed_retention)
ORDER BY requested_at_ms, kind, target;

-- name: FinishRetentionJob :exec
DELETE FROM retention_jobs WHERE kind = $1 AND target = $2 AND requested_at_ms = $3;
