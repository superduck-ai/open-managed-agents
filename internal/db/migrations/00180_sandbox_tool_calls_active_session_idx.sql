-- +goose Up
CREATE INDEX IF NOT EXISTS sandbox_tool_calls_active_session_v1_idx
    ON sandbox_tool_calls (organization_uuid, workspace_uuid, code_session_uuid)
    WHERE state IN ('pending', 'dispatched', 'running', 'cancel_requested');

-- +goose Down
DROP INDEX IF EXISTS sandbox_tool_calls_active_session_v1_idx;
