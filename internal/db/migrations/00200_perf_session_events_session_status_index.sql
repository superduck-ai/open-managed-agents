-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_status_id_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_session_status_id_v1_idx
    ON session_events (workspace_uuid, session_uuid, id DESC)
    WHERE deleted_at IS NULL
      AND event_type IN (
          'session.status_running',
          'session.status_idle',
          'session.status_rescheduled',
          'session.status_terminated'
      );

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_status_id_v1_idx;
