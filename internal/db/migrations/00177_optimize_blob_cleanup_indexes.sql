-- +goose Up
CREATE INDEX sandbox_tool_calls_result_object_key_v1_idx
    ON sandbox_tool_calls (workspace_uuid, result_object_key)
    WHERE result_object_key IS NOT NULL;

CREATE INDEX code_session_internal_events_payload_blob_v1_idx
    ON code_session_internal_events (workspace_uuid, payload_blob_uuid)
    WHERE payload_blob_uuid IS NOT NULL
      AND deleted_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS code_session_internal_events_payload_blob_v1_idx;
DROP INDEX IF EXISTS sandbox_tool_calls_result_object_key_v1_idx;
