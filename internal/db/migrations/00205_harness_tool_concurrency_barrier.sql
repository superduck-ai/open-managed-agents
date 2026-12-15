-- +goose Up
ALTER TABLE harness_tool_calls
    ADD COLUMN concurrency_safe boolean NOT NULL DEFAULT false;

ALTER TABLE harness_tool_calls
    DROP CONSTRAINT IF EXISTS harness_tool_calls_dispatch_state_check;

ALTER TABLE harness_tool_calls
    ADD CONSTRAINT harness_tool_calls_dispatch_state_check
    CHECK (dispatch_state IN ('', 'pending_approval', 'staged', 'queued', 'waiting_sandbox', 'dispatched', 'completed', 'cancelled'));

-- +goose Down
ALTER TABLE harness_tool_calls
    DROP CONSTRAINT IF EXISTS harness_tool_calls_dispatch_state_check;

ALTER TABLE harness_tool_calls
    ADD CONSTRAINT harness_tool_calls_dispatch_state_check
    CHECK (dispatch_state IN ('', 'pending_approval', 'queued', 'waiting_sandbox', 'dispatched', 'completed', 'cancelled'));

ALTER TABLE harness_tool_calls
    DROP COLUMN concurrency_safe;
