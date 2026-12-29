-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS session_events_control_reply_lookup_idx;
CREATE INDEX CONCURRENTLY session_events_control_reply_lookup_idx
    ON session_events (workspace_uuid, session_uuid, tool_use_id, id)
    WHERE deleted_at IS NULL
      AND event_type IN ('user.custom_tool_result', 'user.tool_confirmation', 'user.tool_result')
      AND tool_use_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS session_events_interrupt_lookup_idx;
CREATE INDEX CONCURRENTLY session_events_interrupt_lookup_idx
    ON session_events (workspace_uuid, session_uuid, id)
    WHERE deleted_at IS NULL
      AND event_type = 'user.interrupt';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_interrupt_lookup_idx;
DROP INDEX CONCURRENTLY IF EXISTS session_events_control_reply_lookup_idx;
