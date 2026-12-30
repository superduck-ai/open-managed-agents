-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_failures_v2_idx;
CREATE INDEX CONCURRENTLY session_events_workspace_session_failures_v2_idx
    ON session_events (workspace_uuid, session_uuid, created_at)
    WHERE deleted_at IS NULL
      AND (
          (event_type = 'session.status_idle' AND payload->'stop_reason'->>'type' = 'retries_exhausted')
          OR (event_type = 'session.error' AND payload->'error'->'retry_status'->>'type' IN ('exhausted', 'terminal'))
      );

DROP INDEX CONCURRENTLY IF EXISTS deployments_workspace_agent_external_created_v1_idx;
CREATE INDEX CONCURRENTLY deployments_workspace_agent_external_created_v1_idx
    ON deployments (workspace_uuid, agent_external_id, created_at DESC, uuid DESC)
    WHERE deleted_at IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS environments_workspace_archived_created_v1_idx;
CREATE INDEX CONCURRENTLY environments_workspace_archived_created_v1_idx
    ON environments (workspace_uuid, created_at DESC, uuid DESC)
    WHERE deleted_at IS NULL AND archived_at IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS environments_workspace_archived_created_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS deployments_workspace_agent_external_created_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_failures_v2_idx;
