-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_input_requests_pending_outbox_idx
    ON session_input_requests (next_attempt_at ASC, id ASC)
    WHERE NOT handoff_completed;
CREATE INDEX CONCURRENTLY IF NOT EXISTS session_input_requests_session_pending_idx
    ON session_input_requests (organization_uuid, workspace_uuid, session_uuid, id ASC)
    WHERE NOT handoff_completed;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_input_requests_session_pending_idx;
DROP INDEX CONCURRENTLY IF EXISTS session_input_requests_pending_outbox_idx;
