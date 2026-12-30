-- +goose Up
ALTER TABLE environment_sandboxes
    ADD COLUMN IF NOT EXISTS pool_entry_uuid uuid,
    ADD COLUMN IF NOT EXISTS pool_create_hash text;

CREATE TABLE IF NOT EXISTS environment_sandbox_pool (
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

CREATE INDEX IF NOT EXISTS environment_sandbox_pool_acquire_idx
    ON environment_sandbox_pool (organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash, last_released_at DESC, uuid)
    WHERE state = 'idle_paused';

CREATE INDEX IF NOT EXISTS environment_sandbox_pool_evict_idx
    ON environment_sandbox_pool (state, last_released_at, uuid)
    WHERE state IN ('idle_paused', 'draining');

CREATE INDEX IF NOT EXISTS environment_sandbox_pool_live_key_v1_idx
    ON environment_sandbox_pool (organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash)
    WHERE state IN ('leased', 'idle_paused');

CREATE INDEX IF NOT EXISTS environment_sandbox_pool_orphaned_leased_idx
    ON environment_sandbox_pool (updated_at, uuid)
    WHERE state = 'leased';

CREATE INDEX IF NOT EXISTS environment_sandbox_pool_template_live_v1_idx
    ON environment_sandbox_pool (template)
    WHERE state IN ('leased', 'idle_paused', 'draining');

CREATE INDEX IF NOT EXISTS environment_sandboxes_pool_reservation_reconcile_idx
    ON environment_sandboxes (phase_started_at, uuid)
    WHERE provider_sandbox_id IS NULL AND pool_create_hash IS NOT NULL;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF to_regclass('environment_sandbox_pool') IS NOT NULL AND EXISTS (
        SELECT 1 FROM environment_sandbox_pool
        WHERE state IN ('leased', 'idle_paused', 'draining')
    ) THEN
        RAISE EXCEPTION 'cannot roll back migration 00196 while live environment_sandbox_pool entries (leased, idle_paused, draining) remain; disable pool_enabled and drain the pool first';
    END IF;
    IF EXISTS (
        SELECT 1 FROM environment_sandboxes
        WHERE pool_create_hash IS NOT NULL
          AND provider_sandbox_id IS NULL
          AND state IN ('creating', 'failed', 'stopped')
    ) THEN
        RAISE EXCEPTION 'cannot roll back migration 00196 while unresolved pool create reservations remain in environment_sandboxes';
    END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX IF EXISTS environment_sandboxes_pool_reservation_reconcile_idx;
DROP TABLE IF EXISTS environment_sandbox_pool;

ALTER TABLE environment_sandboxes
    DROP COLUMN IF EXISTS pool_create_hash,
    DROP COLUMN IF EXISTS pool_entry_uuid;
