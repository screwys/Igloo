-- +goose Up
-- First attempts are claimed before retries.
DROP INDEX idx_profile_jobs_claim;
CREATE INDEX idx_profile_jobs_claim ON profile_jobs((attempts > 0), requested_at_ms DESC, channel_id, next_attempt_at_ms, lease_until_ms, lease_owner) WHERE requested_revision > completed_revision;

-- +goose Down
DROP INDEX idx_profile_jobs_claim;
CREATE INDEX idx_profile_jobs_claim ON profile_jobs(requested_at_ms DESC, channel_id, next_attempt_at_ms, lease_until_ms, lease_owner) WHERE requested_revision > completed_revision;
