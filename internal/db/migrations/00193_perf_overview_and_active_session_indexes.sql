-- +goose NO TRANSACTION

-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_overview_v1_idx;
CREATE INDEX CONCURRENTLY IF NOT EXISTS sessions_workspace_overview_v1_idx
    ON sessions (workspace_uuid, organization_uuid, created_at)
    INCLUDE (uuid, agent_uuid, agent_external_id)
    WHERE deleted_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sessions_workspace_overview_v1_idx;
