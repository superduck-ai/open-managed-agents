-- +goose Up
ALTER TABLE harness_tool_calls
    ADD COLUMN pool text NOT NULL DEFAULT '' CHECK (pool IN ('', 'sandbox', 'mcp', 'host')),
    ADD COLUMN dispatch_state text NOT NULL DEFAULT '' CHECK (dispatch_state IN ('', 'pending_approval', 'queued', 'dispatched', 'completed', 'cancelled')),
    ADD COLUMN published_at timestamptz,
    ADD COLUMN dispatched_at timestamptz,
    ADD COLUMN sandbox_call_uuid uuid;

CREATE INDEX harness_tool_calls_dispatch_idx
    ON harness_tool_calls (id)
    WHERE dispatch_state = 'queued' AND published_at IS NULL;

CREATE INDEX harness_tool_calls_unsettled_sandbox_idx
    ON harness_tool_calls (id)
    WHERE pool = 'sandbox' AND dispatch_state = 'dispatched' AND result_text IS NULL AND sandbox_call_uuid IS NOT NULL;

-- +goose Down
DROP INDEX harness_tool_calls_unsettled_sandbox_idx;
DROP INDEX harness_tool_calls_dispatch_idx;
ALTER TABLE harness_tool_calls
    DROP COLUMN sandbox_call_uuid,
    DROP COLUMN dispatched_at,
    DROP COLUMN published_at,
    DROP COLUMN dispatch_state,
    DROP COLUMN pool;
