-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_updated_v1_idx
    ON sessions (workspace_uuid, updated_at DESC, uuid DESC)
    WHERE deleted_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_updated_v1_idx;
