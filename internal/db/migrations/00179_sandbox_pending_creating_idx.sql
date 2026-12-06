-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS environment_sandboxes_pending_creating_v1_idx
    ON environment_sandboxes (organization_uuid, workspace_uuid, environment_uuid, template)
    WHERE state = 'creating' AND provider_sandbox_id IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_pending_creating_v1_idx;
