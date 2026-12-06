-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_model_request_end_backfill_v1_idx
    ON session_events (created_at, uuid)
    WHERE deleted_at IS NULL
      AND event_type = 'span.model_request_end';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_model_request_end_backfill_v1_idx;
