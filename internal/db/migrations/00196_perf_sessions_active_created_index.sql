-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_created_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_active_created_v1_idx
    ON sessions (workspace_uuid, created_at DESC, uuid DESC)
    WHERE deleted_at IS NULL AND archived_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_active_created_v1_idx;
