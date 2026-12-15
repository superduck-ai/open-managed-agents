-- +goose Up
ALTER TABLE harness_tool_calls
    ADD COLUMN result_media text,
    ADD COLUMN mcp_result_media text;

-- +goose Down
ALTER TABLE harness_tool_calls
    DROP COLUMN IF EXISTS mcp_result_media,
    DROP COLUMN IF EXISTS result_media;
