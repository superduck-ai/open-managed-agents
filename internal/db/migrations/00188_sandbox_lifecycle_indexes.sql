-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_session_created_idx;
CREATE INDEX CONCURRENTLY code_sessions_session_created_idx
    ON code_sessions (workspace_uuid, session_uuid, created_at DESC, uuid DESC);

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_reclaim_scan_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_reclaim_scan_idx
    ON environment_sandboxes (uuid)
    WHERE provider_sandbox_id IS NOT NULL AND state IN ('running', 'stopping');

DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_active_code_session_idx;
CREATE INDEX CONCURRENTLY sandbox_tool_calls_active_code_session_idx
    ON sandbox_tool_calls (code_session_uuid)
    WHERE state IN ('pending', 'dispatched', 'running', 'cancel_requested');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_active_code_session_idx;
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_reclaim_scan_idx;
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_session_created_idx;
