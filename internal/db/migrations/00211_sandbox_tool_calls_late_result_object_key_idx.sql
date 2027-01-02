-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS sandbox_tool_calls_late_result_object_key_v1_idx
    ON sandbox_tool_calls (workspace_uuid, (late_result->>'object_key'))
    WHERE late_result->>'object_key' IS NOT NULL;

-- +goose StatementBegin
DO $$
DECLARE
    idx_valid boolean;
BEGIN
    SELECT i.indisvalid
      INTO idx_valid
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
      JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = current_schema()
       AND c.relname = 'sandbox_tool_calls_late_result_object_key_v1_idx';
    IF idx_valid IS NOT TRUE THEN
        RAISE EXCEPTION 'index sandbox_tool_calls_late_result_object_key_v1_idx is invalid; run DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_late_result_object_key_v1_idx; and retry migration';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_late_result_object_key_v1_idx;
