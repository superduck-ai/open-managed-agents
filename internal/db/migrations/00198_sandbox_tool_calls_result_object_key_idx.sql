-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_result_object_key_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS sandbox_tool_calls_result_object_key_idx
    ON sandbox_tool_calls (workspace_uuid, result_object_key)
    WHERE result_object_key IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_result_object_key_idx;
