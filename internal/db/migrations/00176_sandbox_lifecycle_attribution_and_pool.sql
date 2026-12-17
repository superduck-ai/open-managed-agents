-- +goose Up
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_state_check
    CHECK (state IN ('creating', 'running', 'paused', 'stopping', 'stopped', 'failed')) NOT VALID;

ALTER TABLE environment_sandboxes
    ADD COLUMN phase_state text NOT NULL DEFAULT 'preparing'
        CHECK (phase_state IN ('preparing', 'tool_executing', 'port_serving', 'idle_running', 'paused', 'stopping', 'terminal')),
    ADD COLUMN phase_started_at timestamptz NOT NULL DEFAULT NOW(),
    ADD COLUMN lease_expires_at timestamptz,
    ADD COLUMN pool_entry_uuid uuid,
    ADD COLUMN pool_create_hash text,
    ADD COLUMN pause_pending_until timestamptz;

CREATE TABLE environment_sandbox_pool (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    environment_uuid uuid NOT NULL,
    template text NOT NULL,
    network_policy_hash text NOT NULL,
    provider_sandbox_id text NOT NULL UNIQUE,
    state text NOT NULL CHECK (state IN ('leased', 'idle_paused', 'draining', 'destroyed')),
    leased_sandbox_uuid uuid,
    lease_count bigint NOT NULL DEFAULT 1,
    last_leased_at timestamptz NOT NULL DEFAULT NOW(),
    last_released_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT NOW(),
    updated_at timestamptz NOT NULL DEFAULT NOW(),
    destroyed_at timestamptz
);

CREATE INDEX environment_sandbox_pool_acquire_idx
    ON environment_sandbox_pool (organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash, last_released_at DESC, uuid)
    WHERE state = 'idle_paused';

CREATE INDEX environment_sandbox_pool_evict_idx
    ON environment_sandbox_pool (state, last_released_at, uuid)
    WHERE state IN ('idle_paused', 'draining');

CREATE INDEX environment_sandbox_pool_live_key_v1_idx
    ON environment_sandbox_pool (organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash)
    WHERE state IN ('leased', 'idle_paused');

CREATE INDEX environment_sandbox_pool_orphaned_leased_idx
    ON environment_sandbox_pool (updated_at, uuid)
    WHERE state = 'leased';

-- +goose Down
DROP TABLE IF EXISTS environment_sandbox_pool;

ALTER TABLE environment_sandboxes
    DROP COLUMN IF EXISTS pause_pending_until,
    DROP COLUMN IF EXISTS pool_create_hash,
    DROP COLUMN IF EXISTS pool_entry_uuid,
    DROP COLUMN IF EXISTS lease_expires_at,
    DROP COLUMN IF EXISTS phase_started_at,
    DROP COLUMN IF EXISTS phase_state;

UPDATE environment_sandboxes SET state = 'running' WHERE state = 'paused';
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_state_check
    CHECK (state IN ('creating', 'running', 'stopping', 'stopped', 'failed'));
