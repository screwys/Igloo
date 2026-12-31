-- +goose Up
-- Small images and other content are claimed by separate loops.
DROP INDEX idx_media_objects_claim;
CREATE INDEX idx_media_objects_claim ON media_objects(download_lane, (CASE WHEN storage_class = 'state_ssd' AND content_type LIKE 'image/%' THEN 1 ELSE 0 END), next_attempt_at_ms, attempts, updated_at_ms DESC, id DESC, lease_until_ms) WHERE job_state IN ('queued', 'downloading') AND (source_url != '' OR object_key LIKE 'derived:video-thumbnail:%');

-- +goose Down
DROP INDEX idx_media_objects_claim;
CREATE INDEX idx_media_objects_claim ON media_objects(download_lane, next_attempt_at_ms, attempts, updated_at_ms DESC, id DESC, lease_until_ms) WHERE job_state IN ('queued', 'downloading') AND (source_url != '' OR object_key LIKE 'derived:video-thumbnail:%');
