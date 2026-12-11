-- +goose Up
-- Ingest reads an X account's combined timeline on every pass, so it no longer
-- tracks separate replies and reposts reads.
ALTER TABLE ingest_state DROP COLUMN full_fetch_at;

-- +goose Down
ALTER TABLE ingest_state ADD COLUMN full_fetch_at DOUBLE PRECISION NOT NULL DEFAULT 0;
