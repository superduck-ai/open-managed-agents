-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v2_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_live_state_v2_idx
    ON environment_sandboxes (state)
    WHERE state IN ('creating', 'running', 'paused', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v1_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_reclaim_scan_v2_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_reclaim_scan_v2_idx
    ON environment_sandboxes (uuid)
    WHERE provider_sandbox_id IS NOT NULL AND state IN ('creating', 'running', 'paused', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_reclaim_scan_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_template_live_v2_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_template_live_v2_idx
    ON environment_sandboxes (template, created_at)
    WHERE state IN ('creating', 'running', 'paused', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_template_live_v1_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_orphan_creating_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_orphan_creating_idx
    ON environment_sandboxes (created_at, uuid)
    WHERE state = 'creating' AND provider_sandbox_id IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_pending_creating_v1_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_pending_creating_v1_idx
    ON environment_sandboxes (organization_uuid, workspace_uuid, environment_uuid, template)
    WHERE state = 'creating' AND provider_sandbox_id IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_pending_creating_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_orphan_creating_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_template_live_v1_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_template_live_v1_idx
    ON environment_sandboxes (template, created_at)
    WHERE state IN ('creating', 'running', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_template_live_v2_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_reclaim_scan_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_reclaim_scan_idx
    ON environment_sandboxes (uuid)
    WHERE provider_sandbox_id IS NOT NULL AND state IN ('running', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_reclaim_scan_v2_idx;

DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v1_idx;
CREATE INDEX CONCURRENTLY environment_sandboxes_live_state_v1_idx
    ON environment_sandboxes (state)
    WHERE state IN ('creating', 'running', 'stopping');
DROP INDEX CONCURRENTLY IF EXISTS environment_sandboxes_live_state_v2_idx;
