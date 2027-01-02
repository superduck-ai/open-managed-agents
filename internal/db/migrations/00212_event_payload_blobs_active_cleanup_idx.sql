-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS event_payload_blobs_active_cleanup_v1_idx
    ON event_payload_blobs (updated_at, uuid)
    WHERE state IN ('pending', 'attached');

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
       AND c.relname = 'event_payload_blobs_active_cleanup_v1_idx';
    IF idx_valid IS NOT TRUE THEN
        RAISE EXCEPTION 'index event_payload_blobs_active_cleanup_v1_idx is invalid; run DROP INDEX CONCURRENTLY IF EXISTS event_payload_blobs_active_cleanup_v1_idx; and retry migration';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS event_payload_blobs_active_cleanup_v1_idx;
