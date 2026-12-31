-- name: PublishedMediaFiles :many
SELECT object_id, file_path FROM media_objects
WHERE published_revision > 0 AND file_path != ''
ORDER BY file_path;

-- name: WithdrawMissingMedia :exec
UPDATE media_objects m
SET published_revision = 0, published_source_url = '',
    job_state = CASE
        WHEN NOT EXISTS (SELECT 1 FROM assets a WHERE m.object_id IN (a.object_id, a.desired_object_id)
                         AND a.lifecycle_state = 'active') THEN 'pruned'
        WHEN m.source_url = '' AND m.object_key NOT LIKE 'derived:video-thumbnail:%' THEN 'server_missing'
        ELSE 'queued'
    END,
    download_lane = CASE
        WHEN EXISTS (SELECT 1 FROM assets a WHERE a.desired_object_id = m.object_id AND a.lifecycle_state = 'active'
                     AND (a.asset_kind = 'post_thumbnail' OR a.required_reason IN ('bookmark', 'like', 'manual'))) THEN 'current'
        ELSE 'backfill'
    END,
    attempts = 0, next_attempt_at_ms = 0, last_error_kind = '', last_error = '',
    lease_owner = '', lease_until_ms = 0
WHERE m.object_id IN (SELECT jsonb_array_elements_text(sqlc.arg(object_ids)::jsonb))
  AND m.published_revision > 0;

-- name: AdvanceMissingAssets :exec
UPDATE assets SET revision = revision + 1, updated_at_ms = sqlc.arg(now_ms)
WHERE object_id IN (SELECT jsonb_array_elements_text(sqlc.arg(object_ids)::jsonb));

-- name: RequestMissingProfileMedia :exec
INSERT INTO profile_jobs (channel_id, requested_revision, completed_revision, requested_at_ms, updated_at_ms)
SELECT cp.channel_id, 1, 0,
       CASE WHEN EXISTS (SELECT 1 FROM channel_follows f WHERE f.channel_id = cp.channel_id)
            THEN sqlc.arg(now_ms)::bigint ELSE cp.observed_at_ms END,
       sqlc.arg(now_ms)::bigint
FROM channel_profiles cp
WHERE cp.channel_id IN (
    SELECT a.owner_id FROM assets a
    WHERE a.owner_kind = 'channel' AND a.asset_kind IN ('avatar', 'banner')
      AND a.object_id IN (SELECT jsonb_array_elements_text(sqlc.arg(object_ids)::jsonb))
)
ON CONFLICT (channel_id) DO UPDATE SET
    requested_revision = GREATEST(profile_jobs.requested_revision, profile_jobs.completed_revision + 1),
    requested_at_ms = excluded.requested_at_ms,
    attempts = 0, next_attempt_at_ms = 0, last_error = '',
    updated_at_ms = excluded.updated_at_ms;

-- name: MissingVideoThumbnails :many
SELECT a.asset_id, a.owner_kind, a.owner_id, a.media_index, a.required_reason, m.updated_at_ms,
       COALESCE((
           SELECT p.object_id FROM assets p
           JOIN media_objects po ON po.object_id = p.object_id
           WHERE p.owner_kind = a.owner_kind AND p.owner_id = a.owner_id
             AND p.asset_kind IN ('video_stream', 'post_media') AND p.lifecycle_state = 'active'
           ORDER BY p.asset_kind = 'video_stream' DESC, po.content_type LIKE 'video/%' DESC, p.media_index
           LIMIT 1
       ), '')::text AS source_object_id
FROM assets a
JOIN media_objects m ON m.object_id = a.object_id
WHERE a.asset_kind = 'post_thumbnail' AND a.lifecycle_state = 'active'
  AND a.object_id = a.desired_object_id AND m.job_state = 'server_missing'
  AND a.object_id IN (SELECT jsonb_array_elements_text(sqlc.arg(object_ids)::jsonb));
