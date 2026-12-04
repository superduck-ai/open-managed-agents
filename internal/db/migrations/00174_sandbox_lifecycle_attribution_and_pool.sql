-- +goose Up
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_state_check
    CHECK (state IN ('creating', 'running', 'paused', 'stopping', 'stopped', 'failed'));

ALTER TABLE environment_sandboxes
    ADD COLUMN phase_state text NOT NULL DEFAULT 'preparing'
        CHECK (phase_state IN ('preparing', 'tool_executing', 'port_serving', 'idle_running', 'paused', 'stopping', 'terminal')),
    ADD COLUMN phase_started_at timestamptz NOT NULL DEFAULT NOW(),
    ADD COLUMN preparing_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN tool_executing_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN port_serving_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN idle_running_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN paused_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN stopping_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN lease_expires_at timestamptz,
    ADD COLUMN provider_lease_count bigint NOT NULL DEFAULT 0,
    ADD COLUMN pool_entry_uuid uuid;

UPDATE environment_sandboxes
SET phase_state = CASE
        WHEN state IN ('stopped', 'failed') THEN 'terminal'
        WHEN state = 'stopping' THEN 'stopping'
        WHEN state = 'paused' THEN 'paused'
        WHEN state = 'running' THEN 'idle_running'
        ELSE 'preparing'
    END,
    phase_started_at = COALESCE(stopped_at, updated_at, created_at);

DROP INDEX IF EXISTS environment_sandboxes_live_state_v1_idx;
CREATE INDEX environment_sandboxes_live_state_v1_idx
    ON environment_sandboxes (state)
    WHERE state IN ('creating', 'running', 'paused', 'stopping');

CREATE INDEX environment_sandboxes_orphan_creating_idx
    ON environment_sandboxes (created_at, uuid)
    WHERE state = 'creating' AND provider_sandbox_id IS NOT NULL;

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

-- +goose Down
DROP TABLE IF EXISTS environment_sandbox_pool;
DROP INDEX IF EXISTS environment_sandboxes_orphan_creating_idx;
DROP INDEX IF EXISTS environment_sandboxes_live_state_v1_idx;
CREATE INDEX environment_sandboxes_live_state_v1_idx
    ON environment_sandboxes (state)
    WHERE state IN ('creating', 'running', 'stopping');

ALTER TABLE environment_sandboxes
    DROP COLUMN IF EXISTS pool_entry_uuid,
    DROP COLUMN IF EXISTS provider_lease_count,
    DROP COLUMN IF EXISTS lease_expires_at,
    DROP COLUMN IF EXISTS stopping_ms,
    DROP COLUMN IF EXISTS paused_ms,
    DROP COLUMN IF EXISTS idle_running_ms,
    DROP COLUMN IF EXISTS port_serving_ms,
    DROP COLUMN IF EXISTS tool_executing_ms,
    DROP COLUMN IF EXISTS preparing_ms,
    DROP COLUMN IF EXISTS phase_started_at,
    DROP COLUMN IF EXISTS phase_state;

UPDATE environment_sandboxes SET state = 'running' WHERE state = 'paused';
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_state_check
    CHECK (state IN ('creating', 'running', 'stopping', 'stopped', 'failed'));
