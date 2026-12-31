-- +goose Up
-- Trims requested by a settings change. target is a platform, a channel ID, or
-- empty when the kind covers everything.
CREATE TABLE retention_jobs (
    kind TEXT NOT NULL CHECK (kind IN ('videos', 'x_media', 'x_profile_history')),
    target TEXT NOT NULL,
    requested_at_ms BIGINT NOT NULL,
    PRIMARY KEY (kind, target)
);

-- +goose Down
DROP TABLE retention_jobs;
