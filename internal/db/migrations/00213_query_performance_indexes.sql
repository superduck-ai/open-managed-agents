-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS sandbox_tool_calls_active_due_idx
    ON sandbox_tool_calls (id)
    WHERE state IN ('pending', 'dispatched', 'running', 'cancel_requested');

CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_turns_session_thread_idx
    ON harness_turns (session_uuid, thread_uuid);

CREATE INDEX CONCURRENTLY IF NOT EXISTS code_session_internal_events_range_idx
    ON code_session_internal_events (workspace_uuid, code_session_uuid, sequence_num);

DROP INDEX CONCURRENTLY IF EXISTS harness_tool_calls_batch_idx;

DROP INDEX CONCURRENTLY IF EXISTS message_batch_requests_batch_index_v2_idx;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_batch_requests_batch_index_v2_idx
    ON message_batch_requests (message_batch_uuid, request_index);

CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_tool_calls_batch_idx
    ON harness_tool_calls (session_uuid, thread_uuid, message_id, call_index);

DROP INDEX CONCURRENTLY IF EXISTS code_session_internal_events_range_idx;

DROP INDEX CONCURRENTLY IF EXISTS harness_turns_session_thread_idx;

DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_active_due_idx;
