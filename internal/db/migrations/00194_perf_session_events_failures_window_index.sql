-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_failures_window_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_failures_window_v1_idx
    ON session_events (workspace_uuid, organization_uuid, created_at, session_uuid)
    WHERE deleted_at IS NULL
      AND (
          (event_type = 'session.status_idle' AND payload->'stop_reason'->>'type' = 'retries_exhausted')
          OR (event_type = 'session.error' AND payload->'error'->'retry_status'->>'type' IN ('exhausted', 'terminal'))
      );

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_failures_window_v1_idx;
