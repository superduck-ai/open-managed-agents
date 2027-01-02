-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_tool_result_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_events_workspace_session_tool_result_v1_idx
    ON session_events (workspace_uuid, session_uuid, id)
    WHERE deleted_at IS NULL
      AND event_type = 'agent.tool_result';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_workspace_session_tool_result_v1_idx;
