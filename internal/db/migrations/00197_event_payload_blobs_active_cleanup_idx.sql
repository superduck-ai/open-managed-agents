-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS event_payload_blobs_active_cleanup_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS event_payload_blobs_active_cleanup_idx
    ON event_payload_blobs (updated_at, uuid)
    WHERE state IN ('pending', 'attached');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS event_payload_blobs_active_cleanup_idx;
