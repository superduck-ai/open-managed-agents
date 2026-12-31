-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_overview_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_overview_v1_idx
    ON sessions (workspace_uuid, organization_uuid, created_at)
    INCLUDE (uuid, agent_uuid, agent_external_id)
    WHERE deleted_at IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_failures_window_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_failures_window_v1_idx
    ON session_events (workspace_uuid, organization_uuid, created_at, session_uuid)
    WHERE deleted_at IS NULL
      AND (
          (event_type = 'session.status_idle' AND payload->'stop_reason'->>'type' = 'retries_exhausted')
          OR (event_type = 'session.error' AND payload->'error'->'retry_status'->>'type' IN ('exhausted', 'terminal'))
      );

DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_updated_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_active_updated_v1_idx
    ON sessions (workspace_uuid, updated_at DESC, uuid DESC)
    WHERE deleted_at IS NULL AND archived_at IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_created_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_active_created_v1_idx
    ON sessions (workspace_uuid, created_at DESC, uuid DESC)
    WHERE deleted_at IS NULL AND archived_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_created_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_updated_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_failures_window_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_overview_v1_idx;
