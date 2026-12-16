-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS code_session_internal_events_compaction_session_idx
    ON code_session_internal_events (code_session_uuid, sequence_num DESC)
    WHERE deleted_at IS NULL AND is_compaction;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS code_session_internal_events_compaction_session_idx;
