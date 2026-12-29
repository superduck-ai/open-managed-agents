-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_failure_types_v1_idx;
CREATE INDEX CONCURRENTLY session_events_workspace_session_failure_types_v1_idx
    ON session_events (workspace_uuid, session_uuid, event_type, created_at)
    WHERE deleted_at IS NULL
      AND event_type IN ('session.status_idle', 'session.error');
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_effective_order_v1_idx;
CREATE INDEX CONCURRENTLY session_events_workspace_session_effective_order_v1_idx
    ON session_events (workspace_uuid, session_external_id, COALESCE(processed_at, created_at), id)
    WHERE deleted_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_effective_order_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_failure_types_v1_idx;
