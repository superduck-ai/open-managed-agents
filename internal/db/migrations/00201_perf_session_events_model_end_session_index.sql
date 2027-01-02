-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_model_end_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_session_model_end_v1_idx
    ON session_events (workspace_uuid, session_uuid, id)
    WHERE deleted_at IS NULL
      AND event_type = 'span.model_request_end';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_model_end_v1_idx;
