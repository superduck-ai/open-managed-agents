-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v2_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_live_state_v2_idx
    ON environment_sandboxes (state)
    WHERE state IN ('creating', 'running', 'paused', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v1_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_orphan_creating_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_orphan_creating_idx
    ON environment_sandboxes (created_at, uuid)
    WHERE state = 'creating' AND provider_sandbox_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_pending_creating_v1_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_pending_creating_v1_idx
    ON environment_sandboxes (organization_uuid, workspace_uuid, environment_uuid, template)
    WHERE state = 'creating' AND provider_sandbox_id IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_active_session_v1_idx;
CREATE INDEX CONCURRENTLY sandbox_tool_calls_active_session_v1_idx
    ON sandbox_tool_calls (organization_uuid, workspace_uuid, code_session_uuid)
    WHERE state IN ('pending', 'dispatched', 'running', 'cancel_requested');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_active_session_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_pending_creating_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_orphan_creating_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v1_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_live_state_v1_idx
    ON environment_sandboxes (state)
    WHERE state IN ('creating', 'running', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v2_idx;
