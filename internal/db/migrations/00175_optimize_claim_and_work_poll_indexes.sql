-- +goose Up
CREATE INDEX code_sessions_worker_claim_requested_v1_idx
    ON code_sessions (worker_claim_requested_at, uuid)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND (metadata #>> '{config,worker_transport}') = 'claim'
      AND worker_claim_requested_at IS NOT NULL;

CREATE INDEX sessions_claim_live_status_v1_idx
    ON sessions (workspace_uuid, uuid, organization_uuid)
    WHERE deleted_at IS NULL
      AND status IN ('running', 'rescheduling');

CREATE INDEX environment_work_queued_claim_v1_idx
    ON environment_work (created_at, uuid)
    WHERE deleted_at IS NULL
      AND state = 'queued';

CREATE INDEX environments_self_hosted_v1_idx
    ON environments (workspace_uuid, uuid, organization_uuid)
    WHERE (config ->> 'type') = 'self_hosted';

CREATE INDEX environment_sandbox_pool_live_key_v1_idx
    ON environment_sandbox_pool (organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash)
    WHERE state IN ('leased', 'idle_paused');

-- +goose Down
DROP INDEX IF EXISTS environment_sandbox_pool_live_key_v1_idx;
DROP INDEX IF EXISTS environments_self_hosted_v1_idx;
DROP INDEX IF EXISTS environment_work_queued_claim_v1_idx;
DROP INDEX IF EXISTS sessions_claim_live_status_v1_idx;
DROP INDEX IF EXISTS code_sessions_worker_claim_requested_v1_idx;
